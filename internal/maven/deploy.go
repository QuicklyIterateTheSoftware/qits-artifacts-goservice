package maven

import (
	"context"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/ingress"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

// ContentHashHeader carries the publisher's content hash on the release pom PUT.
const ContentHashHeader = "X-Artifacts-Content-Hash"

var contentHashFormat = regexp.MustCompile(`^v[0-9]+:[a-z0-9-]+:[0-9a-f]{1,128}$`)

// maxClaim is how much of a checksum PUT is read.
const maxClaim = 512

func itoa(n int) string { return strconv.Itoa(n) }

// deploy answers PUT. The publish guard has already let only a CI run in.
// The order of the checks is the Java service's.
func (h *handler) deploy(w http.ResponseWriter, r *http.Request, repository, path string) {
	d := h.d
	if !h.repository(w, r, repository) {
		return
	}
	// The shape of the content hash, on every PUT, before anything is read.
	contentHash := r.Header.Get(ContentHashHeader)
	if _, sent := r.Header[ContentHashHeader]; sent && !contentHashFormat.MatchString(contentHash) {
		httpkit.Close(w)
		httpkit.Text(w, http.StatusBadRequest, ContentHashHeader+" '"+contentHash+"' is not v<n>:<alg>:<hex>")
		return
	}
	file := fileOf(path)

	// The client's own metadata, with its checksums: read, dropped, 201.
	// Refusing would break mvn deploy on its last request.
	if isMetadata(file) || metadataChecksumAlgorithm(file) != "" {
		if h.drain(w, r) {
			httpkit.Text(w, http.StatusCreated, "accepted\n")
		}
		return
	}

	// A checksum PUT is checked against the stored file and not stored.
	if algorithm := checksumAlgorithm(file); algorithm != "" {
		h.verifyChecksum(w, r, repository, path, algorithm)
		return
	}

	parsed, ok := ParsePath(path)
	volumePath, err := VolumePath(repository, path)
	if !ok || err != nil {
		httpkit.Close(w)
		httpkit.Text(w, http.StatusBadRequest, "not a maven artifact path: "+path+
			" — expected <group segments>/<artifact>/<version>/<file> with the file starting with <artifact>-")
		return
	}

	// Stream to a temp file on the volume: capped, hashed, with the idle timeout.
	temp, err := d.Volume.Stage(r.Context(), httpkit.Upload(w, r, d.Config.UploadIdleTimeout),
		blobfs.WriteOptions{MaxBytes: d.Config.Limits.Maven, Hashes: checksumHashes})
	if err != nil {
		h.uploadFailure(w, err)
		return
	}
	defer temp.Discard()

	mutable := parsed.IsMutable()
	refused := "cannot deploy over the existing " + path + " — version " + parsed.Version + " is immutable here; bump the version"
	if _, timestamped := ParseTimestampedSnapshot(parsed.ArtifactID, parsed.Version, parsed.File); timestamped {
		refused = "cannot deploy over the existing " + path + " — a timestamped snapshot name is unique by construction; " +
			"different bytes at the same name means the client's clock or build counter collided"
	}

	// The migration: an immutable file that is only in the Java store is
	// present. Other bytes are refused; the same bytes are stored here.
	if !mutable {
		if _, err := d.Files.Get(r.Context(), volumePath); errors.Is(err, files.ErrNotFound) {
			digest, err := h.upstreamDigest(r, repository, path)
			switch {
			case err == errAbsent:
			case err != nil: // cannot tell: never treat it as absent
				h.upstreamFailure(w, path, err)
				return
			case digest != temp.SHA256():
				httpkit.Text(w, http.StatusForbidden, refused)
				return
			}
		} else if err != nil {
			h.fail(w, "deploy of "+path, err)
			return
		}
	}

	publish := d.Files.Publish
	if mutable {
		publish = d.Files.Replace
	}
	publisher := ""
	if claims := ingress.Publisher(r.Context()); claims != nil {
		publisher = claims.Subject
	}
	outcome, _, err := publish(r.Context(), temp, files.New{Path: volumePath, Repository: repository, PublishedBy: publisher},
		func(q *store.Queries) error { return upsertFile(r.Context(), q, repository, path, volumePath) })
	switch {
	case err != nil:
		h.fail(w, "deploy of "+path, err)
		return
	case outcome == files.Different:
		httpkit.Text(w, http.StatusForbidden, refused)
		return
	}

	// The content hash counts on the release pom only, after the pom is
	// stored. A conflict answers 409 with the pom already in place.
	if contentHash != "" && parsed.isReleasePom() {
		name := parsed.GroupID + ":" + parsed.ArtifactID
		recorded, err := h.recordContentHash(r, repository, name, parsed.Version, contentHash)
		switch {
		case err != nil && isUpstreamError(err):
			h.upstreamFailure(w, "the content hash of "+name+"@"+parsed.Version, err)
			return
		case err != nil:
			h.fail(w, "content hash of "+path, err)
			return
		case recorded != contentHash:
			httpkit.Text(w, http.StatusConflict, name+"@"+parsed.Version+" already records content hash "+recorded+"; this upload says "+contentHash)
			return
		}
	}
	httpkit.Text(w, http.StatusCreated, "stored\n")
}

// upsertFile writes the maven_file row of a stored file, in the
// transaction that writes its stored_file row.
func upsertFile(ctx context.Context, q *store.Queries, repository, relPath, volumePath string) error {
	row := store.MavenUpsertFileParams{Path: volumePath, Repository: repository, RelPath: relPath, File: fileOf(relPath)}
	if p, ok := ParsePath(relPath); ok {
		row.GroupID, row.ArtifactID, row.Version = &p.GroupID, &p.ArtifactID, &p.Version
	}
	return q.MavenUpsertFile(ctx, row)
}

// uploadFailure answers an upload that did not complete. The two kinds of
// 413: the global ceiling has no body; this family's cap has its sentence.
func (h *handler) uploadFailure(w http.ResponseWriter, err error) {
	var tooLarge *blobfs.TooLargeError
	switch {
	case httpkit.UploadFailure(w, err): // the bare 413; the connection closes
	case errors.As(err, &tooLarge):
		httpkit.Text(w, http.StatusRequestEntityTooLarge, httpkit.CapMessage(tooLarge.Limit))
	default: // the client hung up or stood still, or the volume failed
		h.d.Log.Warn("maven: an upload did not complete", "error", err)
		httpkit.Text(w, http.StatusInternalServerError, "Failed to stage upload")
	}
}

// drain reads a body that nothing keeps, under the family's cap. It
// answers the failure itself and reports whether the body was read whole.
func (h *handler) drain(w http.ResponseWriter, r *http.Request) bool {
	limit := h.d.Config.Limits.Maven
	n, err := io.Copy(io.Discard, io.LimitReader(httpkit.Upload(w, r, h.d.Config.UploadIdleTimeout), limit+1))
	if err == nil && n > limit {
		err = &blobfs.TooLargeError{Limit: limit}
	}
	if err != nil {
		h.uploadFailure(w, err)
		return false
	}
	return true
}

// verifyChecksum checks a checksum PUT against the stored file: 201 when
// it matches, 400 naming both values when it does not. Nothing is stored.
func (h *handler) verifyChecksum(w http.ResponseWriter, r *http.Request, repository, path, algorithm string) {
	referenced := strings.TrimSuffix(path, "."+algorithm)
	raw, err := io.ReadAll(io.LimitReader(httpkit.Upload(w, r, h.d.Config.UploadIdleTimeout), maxClaim))
	if err != nil {
		h.uploadFailure(w, err)
		return
	}
	// Java's String.trim: every character up to the space.
	claimed := strings.TrimFunc(strings.ToValidUTF8(string(raw), "�"), func(c rune) bool { return c <= ' ' })
	if claimed == "" {
		httpkit.Text(w, http.StatusBadRequest, "the "+algorithm+" PUT carried no checksum")
		return
	}
	computed, refusal, err := h.checksumOf(r, repository, referenced, algorithm)
	switch {
	case err != nil:
		h.checksumFailure(w, referenced, err)
	case refusal != nil:
		httpkit.Text(w, refusal.status, refusal.message)
	case !strings.EqualFold(claimed, computed):
		httpkit.Text(w, http.StatusBadRequest, "the bytes of "+referenced+" do not match their claimed "+algorithm+
			" (claimed "+claimed+", computed "+computed+")")
	default:
		httpkit.Text(w, http.StatusCreated, "verified\n")
	}
}

// recordContentHash records the publisher's content hash of a release and
// returns the value the ledger holds afterwards. The first value wins: a
// result other than value is a conflict.
func (h *handler) recordContentHash(r *http.Request, repository, name, version, value string) (string, error) {
	ctx := r.Context()
	q := h.d.Queries()
	key := store.MavenGetContentHashParams{Repository: repository, PackageName: name, Version: version}
	recorded, err := q.MavenGetContentHash(ctx, key)
	if err == nil {
		return recorded, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	// The migration: a hash the Java service recorded was first.
	switch first, err := h.upstreamContentHash(r, repository, name, version); {
	case err == nil:
		value = first
	case err != errAbsent:
		return "", upstreamError{err}
	}
	recorded, err = q.MavenRecordContentHash(ctx, store.MavenRecordContentHashParams{Repository: repository, PackageName: name, Version: version, Value: value})
	if errors.Is(err, pgx.ErrNoRows) { // another writer was first
		return q.MavenGetContentHash(ctx, key)
	}
	return recorded, err
}
