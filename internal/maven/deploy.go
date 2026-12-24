package maven

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/contenthash"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/ingress"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/releaseorigin"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

// ContentHashHeader carries the publisher's content hash on the release pom
// PUT. The contenthash family keeps the ledger.
const ContentHashHeader = contenthash.Header

// maxClaim is how much of a checksum PUT is read.
const maxClaim = 512

func itoa(n int) string { return strconv.Itoa(n) }

// deploy answers PUT. The publish guard has already let only a CI run in.
// The order of the checks is the Java service's.
func (h *handler) deploy(w http.ResponseWriter, r *http.Request, repository, path string) {
	d := h.d
	typ, ok := h.repository(w, r, repository)
	if !ok {
		return
	}
	if typ.Key == repositories.MavenProxy.Key {
		httpkit.Close(w)
		httpkit.Text(w, http.StatusMethodNotAllowed, "this maven proxy repository does not accept uploads")
		return
	}
	// The shape of the content hash, on every PUT, before anything is read.
	contentHash := r.Header.Get(ContentHashHeader)
	if _, sent := r.Header[ContentHashHeader]; sent && !contenthash.Valid(contentHash) {
		httpkit.Close(w)
		httpkit.Text(w, http.StatusBadRequest, contenthash.MalformedMessage(contentHash))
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

	// Another repository's name is refused before a byte is stored (qits-5196).
	switch refusal, err := releaseorigin.MayPublish(r.Context(), d.DB, d.Log, "maven", parsed.GroupID+":"+parsed.ArtifactID); {
	case err != nil:
		h.fail(w, r, "deploy of "+path, err)
		return
	case refusal != "":
		httpkit.Close(w)
		httpkit.Text(w, http.StatusForbidden, refusal)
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
		h.fail(w, r, "deploy of "+path, err)
		return
	case outcome == files.Different:
		httpkit.Text(w, http.StatusForbidden, refused)
		return
	}

	// The content hash counts on the release pom only, after the pom is
	// stored. A conflict answers 409 with the pom already in place.
	if contentHash != "" && parsed.isReleasePom() {
		name := parsed.GroupID + ":" + parsed.ArtifactID
		err := contenthash.Record(r.Context(), d, contenthash.Entry{
			Repository: repository, Ecosystem: contenthash.Maven, Name: name, Version: parsed.Version, Value: contentHash,
		})
		var conflict *contenthash.ConflictError
		switch {
		case errors.As(err, &conflict):
			httpkit.Text(w, http.StatusConflict, conflict.Error())
			return
		case err != nil:
			h.fail(w, r, "content hash of "+path, err)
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
		h.checksumFailure(w, r, referenced, err)
	case refusal != nil:
		httpkit.Text(w, refusal.status, refusal.message)
	case !strings.EqualFold(claimed, computed):
		httpkit.Text(w, http.StatusBadRequest, "the bytes of "+referenced+" do not match their claimed "+algorithm+
			" (claimed "+claimed+", computed "+computed+")")
	default:
		httpkit.Text(w, http.StatusCreated, "verified\n")
	}
}
