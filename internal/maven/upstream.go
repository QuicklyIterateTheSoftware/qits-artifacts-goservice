package maven

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/contenthash"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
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

// publishCheckFailure answers a publish that had to ask the Java service
// whether the file is there, and could not. It fails closed: a release is
// immutable, so the publish must not go ahead without the answer.
func (h *handler) publishCheckFailure(w http.ResponseWriter, path string, err error) {
	h.d.Log.Warn("maven: a publish could not ask the Java service", "path", path, "error", err)
	httpkit.Close(w)
	httpkit.Text(w, http.StatusBadGateway, "cannot tell whether "+path+
		" is already in the Java artifact service: it did not answer. Nothing was stored; try again later.")
}

// upstreamSmall reads a small document of the Java service into memory.
// errAbsent when it is not there.
func (h *handler) upstreamSmall(ctx context.Context, r *http.Request, path string, limit int64) ([]byte, error) {
	got, err := h.d.Upstream.Fetch(ctx, upstream.CallerOf(r), path, blobfs.WriteOptions{MaxBytes: limit})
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
// directory, as a listing call (short, skipped for a while after a
// failure). errAbsent when it has none.
func (h *handler) upstreamMetadataDocument(r *http.Request, repository, prefix string) ([]byte, error) {
	if !h.d.Upstream.Enabled() {
		return nil, errAbsent
	}
	return h.upstreamSmall(upstream.Listing(r.Context()), r, upstreamPath(repository, prefix+"/"+MetadataFile), maxUpstreamMetadata)
}

// upstreamChecksum reads the checksum of a file that is only in the Java
// store. errAbsent when the Java service has no such file (it answers 400
// for a checksum of a missing file).
func (h *handler) upstreamChecksum(r *http.Request, repository, referenced, algorithm string) (string, error) {
	if !h.d.Upstream.Enabled() {
		return "", errAbsent
	}
	raw, err := h.upstreamSmall(r.Context(), r, upstreamPath(repository, referenced+"."+algorithm), maxUpstreamChecksum)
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
// file's sha256 (its ETag), within the short timeout. errAbsent when it
// does not have the file. Any other error means "cannot tell": the caller
// must not treat it as absent.
func (h *handler) upstreamDigest(r *http.Request, repository, relPath string) (string, error) {
	there, header, err := h.d.Upstream.Exists(upstream.Bounded(r.Context()), upstream.CallerOf(r), upstreamPath(repository, relPath))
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
	err := h.d.Upstream.Relay(w, r, upstreamPath(repository, relPath), copyOptions(h.d), nil, func(got *upstream.Fetched) error {
		// The client has its bytes; keep the copy even if it hangs up now.
		ctx := context.WithoutCancel(r.Context())
		done, err := keep(ctx, h.d, upstream.CallerOf(r), got, repository, relPath, volumePath)
		if done.hashErr != nil { // the content-hash read asks the Java service again
			h.d.Log.Warn("maven: the content hash of a copied pom was not copied", "path", relPath, "error", done.hashErr)
		}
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

// copyOptions are how a file of the Java service is staged: under this
// family's cap, with the digests of the checksum reads.
func copyOptions(d *app.Deps) blobfs.WriteOptions {
	return blobfs.WriteOptions{MaxBytes: d.Config.Limits.Maven, Hashes: checksumHashes}
}

// kept is the result of keep.
type kept struct {
	// outcome is files.Created when this call stored the file.
	outcome files.Outcome
	size    int64
	// hashErr: the file is stored, the content hash of the pom is not copied.
	hashErr error
}

// keep stores a file that was fetched from the Java service, and for a
// release pom copies its content hash into the ledger. It is the one
// copy implementation: the GET path (relayFile) and Copy both end here.
// A file that a publish stored in the meantime stays as it is.
func keep(ctx context.Context, d *app.Deps, who upstream.Caller, got *upstream.Fetched, repository, relPath, volumePath string) (kept, error) {
	// The ETag of the Java service is the sha256 of the file: do not keep
	// a copy that does not match it.
	if digest := strings.Trim(got.Header.Get("ETag"), `"`); sha256Hex.MatchString(digest) && digest != got.Temp.SHA256() {
		got.Temp.Discard()
		return kept{}, fmt.Errorf("%w: maven: the copied bytes do not match the Java service's ETag", upstream.ErrBroken)
	}
	size := got.Temp.Size()
	outcome, _, err := d.Files.Publish(ctx, got.Temp, files.New{
		Path: volumePath, Repository: repository, Source: files.SourceUpstream,
	}, func(q *store.Queries) error { return upsertFile(ctx, q, repository, relPath, volumePath) })
	if err != nil {
		return kept{}, err
	}
	return kept{outcome: outcome, size: size, hashErr: copyContentHash(ctx, d, who, repository, relPath)}, nil
}

// copyContentHash copies the content hash that the Java service records
// for a release pom into the ledger, unless a row is there. Any other path
// has no hash. The Java route reads the repository "maven" only.
func copyContentHash(ctx context.Context, d *app.Deps, who upstream.Caller, repository, relPath string) error {
	p, ok := ParsePath(relPath)
	if !ok || !p.isReleasePom() || repository != contenthash.RepositoryOf(contenthash.Maven) {
		return nil
	}
	return contenthash.Adopt(ctx, d, who, contenthash.Maven, p.GroupID+":"+p.ArtifactID, p.Version)
}

// ErrDerived: the path names a checksum or a maven-metadata.xml. Those are
// built on every read and never stored, so there is nothing to copy.
var ErrDerived = errors.New("maven: checksum files and maven-metadata.xml are derived, not stored")

// Copy copies one file from the Java service into this store without a
// client read (the backfill). path is the path inside the repository, for
// example eu/wohlben/x/1.0/x-1.0.pom. who is the credential sent to the Java
// service. bytes is the size of the file when copied is true.
//
//   - Stored here already: false, 0, nil. Call it as often as you like.
//   - The Java service has no such file: an error that wraps upstream.ErrNotFound.
//   - No Java service is configured: an error that wraps upstream.ErrOff.
//   - A checksum or maven-metadata.xml path: an error that wraps ErrDerived.
//   - A broken body, or bytes that do not match the Java ETag: an error that
//     wraps upstream.ErrBroken. Nothing is stored.
//
// For a release pom the content hash of the Java ledger is copied too. If
// only that step fails, the error says so and the file stays stored (copied
// is true); the next call for the same path tries the hash again.
func Copy(ctx context.Context, d *app.Deps, who upstream.Caller, repository, path string) (copied bool, bytes int64, err error) {
	if file := fileOf(path); isMetadata(file) || metadataChecksumAlgorithm(file) != "" || checksumAlgorithm(file) != "" {
		return false, 0, fmt.Errorf("maven: copy of %s: %w", path, ErrDerived)
	}
	if _, err := repositories.Find(ctx, d.DB, repository, repositories.MavenPackages); err != nil {
		return false, 0, fmt.Errorf("maven: copy into the repository %s: %w", repository, err)
	}
	volumePath, err := VolumePath(repository, path)
	if err != nil {
		return false, 0, fmt.Errorf("maven: copy of %s: %w", path, err)
	}
	switch _, err := d.Files.Get(ctx, volumePath); {
	case err == nil:
		// Stored. Only a hash that an earlier call could not copy is left.
		if err := copyContentHash(ctx, d, who, repository, path); err != nil {
			return false, 0, fmt.Errorf("maven: %s is stored, its content hash is not copied: %w", path, err)
		}
		return false, 0, nil
	case !errors.Is(err, files.ErrNotFound):
		return false, 0, err
	}
	got, err := d.Upstream.Fetch(ctx, who, upstreamPath(repository, path), copyOptions(d))
	if err != nil {
		return false, 0, fmt.Errorf("maven: copy of %s: %w", path, err)
	}
	defer got.Temp.Discard()
	done, err := keep(ctx, d, who, got, repository, path, volumePath)
	if err != nil {
		return false, 0, fmt.Errorf("maven: copy of %s: %w", path, err)
	}
	// Another writer stored the path first: this call copied nothing.
	if done.outcome != files.Created {
		done.size = 0
	}
	if done.hashErr != nil {
		return done.outcome == files.Created, done.size, fmt.Errorf("maven: %s is stored, its content hash is not copied: %w", path, done.hashErr)
	}
	return done.outcome == files.Created, done.size, nil
}

// isUpstreamFailure reports whether err says that the Java service could
// not answer (it refused, did not answer, or sent a broken body).
func isUpstreamFailure(err error) bool {
	var se *upstream.StatusError
	return errors.As(err, &se) || errors.Is(err, upstream.ErrUnreachable) || errors.Is(err, upstream.ErrBroken)
}
