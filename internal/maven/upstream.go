package maven

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
)

// THE MIGRATION. Every call to the Java service (d.Upstream) of this family
// is in this file. To remove the migration: delete the file, and at each
// call site keep the branch for errAbsent.

// errAbsent: the Java service does not have it, or no Java service is
// configured. The caller answers as if there were no upstream.
var errAbsent = errors.New("maven: not in the Java store")

// The caps of the small documents read from the Java service into memory.
const (
	maxUpstreamMetadata = 16 << 20
	maxUpstreamChecksum = 1 << 10
)

// upstreamPath is the request path of a repository-relative path on the
// Java service, percent-encoded.
func upstreamPath(repository, relPath string) string {
	segments := strings.Split(relPath, "/")
	for i, s := range segments {
		segments[i] = url.PathEscape(s)
	}
	return Mount + "/" + url.PathEscape(repository) + "/" + strings.Join(segments, "/")
}

// absent turns the errors that mean "not there" into errAbsent.
func absent(err error) error {
	if errors.Is(err, upstream.ErrOff) || errors.Is(err, upstream.ErrNotFound) {
		return errAbsent
	}
	return err
}

// upstreamFailure answers a read that the Java service could not complete,
// in this family's shape. It is never a 404: "could not ask" and "not
// there" must not share a status, a Maven client caches an absence.
func (h *handler) upstreamFailure(w http.ResponseWriter, what string, err error) {
	h.d.Log.Warn("maven: the Java service could not answer", "what", what, "error", err)
	var se *upstream.StatusError
	if errors.As(err, &se) && (se.Status == http.StatusUnauthorized || se.Status == http.StatusForbidden) {
		httpkit.Text(w, se.Status, "the Java artifact service refused this credential for "+what)
		return
	}
	httpkit.Text(w, http.StatusBadGateway, "the Java artifact service could not answer for "+what)
}

// upstreamSmall reads a small document of the Java service into memory.
// errAbsent when it is not there.
func (h *handler) upstreamSmall(r *http.Request, path string, limit int64) ([]byte, error) {
	got, err := h.d.Upstream.Fetch(r.Context(), upstream.CallerOf(r), path, blobfs.WriteOptions{MaxBytes: limit})
	if err != nil {
		return nil, absent(err)
	}
	defer got.Temp.Discard()
	f, err := got.Temp.Open()
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}

// upstreamMetadataDocument reads the Java service's maven-metadata.xml of a
// directory. errAbsent when it has none.
func (h *handler) upstreamMetadataDocument(r *http.Request, repository, prefix string) ([]byte, error) {
	if !h.d.Upstream.Enabled() {
		return nil, errAbsent
	}
	return h.upstreamSmall(r, upstreamPath(repository, prefix+"/"+MetadataFile), maxUpstreamMetadata)
}

// upstreamChecksum reads the checksum of a file that is only in the Java
// store. errAbsent when the Java service has no such file (it answers 400
// for a checksum of a missing file).
func (h *handler) upstreamChecksum(r *http.Request, repository, referenced, algorithm string) (string, error) {
	if !h.d.Upstream.Enabled() {
		return "", errAbsent
	}
	raw, err := h.upstreamSmall(r, upstreamPath(repository, referenced+"."+algorithm), maxUpstreamChecksum)
	var se *upstream.StatusError
	if errors.As(err, &se) && se.Status == http.StatusBadRequest {
		return "", errAbsent
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(raw)), nil
}

var sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)

// upstreamDigest asks the Java service whether it has a file, and for the
// file's sha256 (its ETag). errAbsent when it does not have the file. Any
// other error means "cannot tell": the caller must not treat it as absent.
func (h *handler) upstreamDigest(r *http.Request, repository, relPath string) (string, error) {
	there, header, err := h.d.Upstream.Exists(r.Context(), upstream.CallerOf(r), upstreamPath(repository, relPath))
	if err != nil {
		return "", err
	}
	if !there {
		return "", errAbsent
	}
	digest := strings.Trim(header.Get("ETag"), `"`)
	if !sha256Hex.MatchString(digest) {
		return "", errors.New("maven: the Java service named no sha256 ETag for " + relPath)
	}
	return digest, nil
}

// relayFile streams a file from the Java service to the client and keeps
// it: the next read is local. It returns errAbsent when nothing was written
// and the caller answers its own 404. For any other outcome the answer is
// complete or already failed.
func (h *handler) relayFile(w http.ResponseWriter, r *http.Request, repository, relPath, volumePath string) error {
	if !h.d.Upstream.Enabled() {
		return errAbsent
	}
	options := blobfs.WriteOptions{MaxBytes: h.d.Config.Limits.Maven, Hashes: checksumHashes}
	err := h.d.Upstream.Relay(w, r, upstreamPath(repository, relPath), options, nil, func(got *upstream.Fetched) error {
		// The ETag of the Java service is the sha256 of the file: do not
		// keep a copy that does not match it.
		if digest := strings.Trim(got.Header.Get("ETag"), `"`); sha256Hex.MatchString(digest) && digest != got.Temp.SHA256() {
			return errors.New("maven: the copied bytes do not match the Java service's ETag")
		}
		// The client has its bytes; keep the copy even if it hangs up now.
		ctx := context.WithoutCancel(r.Context())
		_, _, err := h.d.Files.Publish(ctx, got.Temp, files.New{
			Path: volumePath, Repository: repository, Source: files.SourceUpstream,
		}, func(q *store.Queries) error { return upsertFile(ctx, q, repository, relPath, volumePath) })
		return err
	})
	switch {
	case err == nil, errors.Is(err, upstream.ErrServed):
		return nil
	case absent(err) == errAbsent:
		return errAbsent
	}
	h.upstreamFailure(w, relPath, err)
	return nil
}

// upstreamContentHash reads the content hash the Java service recorded for
// a release. The Java route reads the repository "maven" only. errAbsent
// when the Java service has no such version or no hash for it.
func (h *handler) upstreamContentHash(r *http.Request, repository, name, version string) (string, error) {
	if !h.d.Upstream.Enabled() || repository != "maven" {
		return "", errAbsent
	}
	var answer struct {
		ContentHash *string `json:"contentHash"`
	}
	path := "/artifacts/content-hashes/maven/" + url.PathEscape(name) + "/-/" + url.PathEscape(version)
	if err := h.d.Upstream.GetJSON(r.Context(), upstream.CallerOf(r), path, 0, &answer); err != nil {
		return "", absent(err)
	}
	if answer.ContentHash == nil || *answer.ContentHash == "" {
		return "", errAbsent
	}
	return *answer.ContentHash, nil
}
