package npm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/contenthash"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
)

// Every call to the Java service (d.Upstream) of this family is in this
// file. To end the migration: delete the file, drop the *javaPackage
// arguments (they are nil when the upstream is off) and answer the 404 of
// tarballMiss directly.

// maxJavaPackument caps the Java packument that is read into memory.
const maxJavaPackument = 64 << 20

// javaPackage is what the Java service holds of one package: its packument's
// versions and dist-tags. A nil *javaPackage means "nothing there" (or the
// upstream is off); its methods work on nil.
type javaPackage struct {
	versions *object // version -> the version object as the Java service wrote it
	tags     *object // tag -> version
}

func (j *javaPackage) version(v string) (node, bool) {
	if j == nil {
		return node{}, false
	}
	n, ok := j.versions.get(v)
	return n, ok && n.kind == kObject
}

func (j *javaPackage) tag(name string) (string, bool) {
	if j == nil {
		return "", false
	}
	n, ok := j.tags.get(name)
	return n.s, ok && n.kind == kString
}

// javaError turns a failed call to the Java service into this family's
// answer. A 401 or 403 of the Java service keeps its status; anything else
// is a 502. what says what could not be done.
func javaError(err error, what string) error {
	var se *upstream.StatusError
	if errors.As(err, &se) && (se.Status == http.StatusUnauthorized || se.Status == http.StatusForbidden) {
		return refuse(se.Status, fmt.Sprintf("the Java artifact service answered %d, so %s", se.Status, what))
	}
	return refuse(http.StatusBadGateway, "the Java artifact service could not answer, so "+what)
}

// javaPackument reads the package's packument from the Java service. It
// returns nil when the upstream is off or the package is not there. Any
// other failure is an error: the caller must not treat the package as
// absent.
func (h *registry) javaPackument(ctx context.Context, who upstream.Caller, repository string, pkg packageName, what string) (*javaPackage, error) {
	if !h.d.Upstream.Enabled() {
		return nil, nil
	}
	// Raw: the tree below keeps the key order and the number text.
	var body json.RawMessage
	err := h.d.Upstream.GetJSON(ctx, who, Mount+"/"+repository+"/"+pkg.escaped(), maxJavaPackument, &body)
	switch {
	case errors.Is(err, upstream.ErrOff), errors.Is(err, upstream.ErrNotFound):
		return nil, nil
	case err != nil:
		return nil, javaError(err, what)
	}
	doc, err := parseJSON(body)
	if err != nil || doc.kind != kObject {
		return nil, javaError(upstream.ErrBroken, what)
	}
	j := &javaPackage{versions: newObject(), tags: newObject()}
	if v, ok := doc.member("versions"); ok && v.kind == kObject {
		j.versions = v.obj
	}
	if t, ok := doc.member("dist-tags"); ok && t.kind == kObject {
		j.tags = t.obj
	}
	return j, nil
}

// The version grammar of the Java service's content-hash route.
var javaHashVersion = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,127}$`)

// javaContentHash reads the content hash the Java service recorded for a
// version, or "" when it recorded none. The Java route reads only the
// repository "npm".
func (h *registry) javaContentHash(ctx context.Context, who upstream.Caller, repository string, pkg packageName, version string) (string, error) {
	if repository != "npm" || !javaHashVersion.MatchString(version) {
		return "", nil
	}
	var answer struct {
		ContentHash *string `json:"contentHash"`
	}
	err := h.d.Upstream.GetJSON(ctx, who, "/artifacts/content-hashes/npm/"+pkg.full+"/-/"+version, 64<<10, &answer)
	switch {
	case errors.Is(err, upstream.ErrOff), errors.Is(err, upstream.ErrNotFound):
		return "", nil
	case err != nil:
		return "", err
	}
	if answer.ContentHash == nil || !contenthash.Valid(*answer.ContentHash) {
		return "", nil
	}
	return *answer.ContentHash, nil
}

// tarballOptions are the checks and digests of a tarball copied from the
// Java service. A tarball there is never larger than the publish cap.
func (h *registry) tarballOptions() blobfs.WriteOptions {
	return blobfs.WriteOptions{MaxBytes: h.d.Config.Limits.NPMPublish, Hashes: []blobfs.Algorithm{blobfs.SHA1, blobfs.SHA512}}
}

// tarballMiss answers a tarball request for a version that has no row here.
// Upstream off, a tombstone here, or not in the Java service: the 404.
// Otherwise the tarball is streamed from the Java service to the client and
// stored with its version row, so the next read is local.
func (h *registry) tarballMiss(w http.ResponseWriter, r *http.Request, repository string, pkg packageName, version string) error {
	missing := refuse(http.StatusNotFound, "no such version: "+pkg.full+"@"+version)
	if !h.d.Upstream.Enabled() {
		return missing
	}
	ctx := r.Context()
	q := h.d.Queries()
	// A version deleted here stays deleted.
	_, err := q.NpmGetTombstone(ctx, store.NpmGetTombstoneParams{Repository: repository, PackageName: pkg.full, Version: version})
	if err == nil {
		return missing
	}
	if !isNoRows(err) {
		return err
	}
	what := "the tarball of " + pkg.full + "@" + version + " could not be read from it"
	var adopt func(*upstream.Fetched) error
	if r.Method != http.MethodHead {
		who := upstream.CallerOf(r)
		java, err := h.javaPackument(ctx, who, repository, pkg, what)
		if err != nil {
			return err
		}
		manifest, ok := java.version(version)
		if !ok {
			return missing
		}
		hash, err := h.javaContentHash(ctx, who, repository, pkg, version)
		if err != nil {
			return javaError(err, what)
		}
		path, err := tarballPath(repository, pkg, version)
		if err != nil {
			return missing
		}
		adopt = func(got *upstream.Fetched) error {
			// The client has its bytes; it may be gone. Store all the same.
			return h.adopt(context.WithoutCancel(ctx), who, repository, pkg, version, path, manifest, java, hash, got.Temp)
		}
	}
	err = h.d.Upstream.Relay(w, r, r.URL.EscapedPath(), h.tarballOptions(), []string{"X-Npm-Integrity"}, adopt)
	switch {
	case err == nil, errors.Is(err, upstream.ErrServed):
		return nil
	case errors.Is(err, upstream.ErrNotFound), errors.Is(err, upstream.ErrOff):
		return missing
	}
	return javaError(err, what)
}

// adoptVersion copies a version that only the Java service has: it fetches
// the tarball, then stores it with its row. For a dist-tag PUT that names
// such a version. ok is false when the Java service does not have it.
func (h *registry) adoptVersion(ctx context.Context, who upstream.Caller, repository string, pkg packageName, version string, java *javaPackage) (ok bool, err error) {
	manifest, there := java.version(version)
	if !there {
		return false, nil
	}
	what := pkg.full + "@" + version + " could not be copied from it"
	path, err := tarballPath(repository, pkg, version)
	if err != nil {
		return false, nil
	}
	hash, err := h.javaContentHash(ctx, who, repository, pkg, version)
	if err != nil {
		return false, javaError(err, what)
	}
	got, err := h.d.Upstream.Fetch(ctx, who, Mount+"/"+repository+"/"+pkg.full+"/-/"+pkg.tarballFile(version), h.tarballOptions())
	switch {
	case errors.Is(err, upstream.ErrNotFound), errors.Is(err, upstream.ErrOff):
		return false, nil
	case err != nil:
		return false, javaError(err, what)
	}
	if err := h.adopt(ctx, who, repository, pkg, version, path, manifest, java, hash, got.Temp); err != nil {
		return false, err
	}
	return true, nil
}

// errTombstoned: the version was deleted here; it is not copied again.
var errTombstoned = errors.New("npm: the version was deleted here")

// adopt stores a tarball that came from the Java service, with the version
// row and the Java dist-tags that name the version (a tag set here stays) in
// one transaction; the content hash follows. The bytes must hash to the integrity
// of the Java packument. A version that is here already is left as it is.
func (h *registry) adopt(ctx context.Context, who upstream.Caller, repository string, pkg packageName, version, path string, manifest node, java *javaPackage, contentHash string, temp *blobfs.Temp) error {
	defer temp.Discard()
	integrity, shasum := integrityOf(temp), temp.Sum(blobfs.SHA1)
	if dist, ok := manifest.member("dist"); ok {
		if claimed, ok := dist.text("integrity"); ok && claimed != integrity {
			return fmt.Errorf("npm: the Java tarball of %s@%s has integrity %s, its packument says %s", pkg.full, version, integrity, claimed)
		}
	}
	_, _, err := h.d.Files.Publish(ctx, temp, files.New{
		Path: path, Repository: repository, ContentType: tarballType, Source: files.SourceUpstream,
	}, func(q *store.Queries) error {
		if err := q.NpmLockPackage(ctx, store.NpmLockPackageParams{Repository: repository, PackageName: pkg.full}); err != nil {
			return err
		}
		_, err := q.NpmGetTombstone(ctx, store.NpmGetTombstoneParams{Repository: repository, PackageName: pkg.full, Version: version})
		if err == nil {
			return errTombstoned
		}
		if !isNoRows(err) {
			return err
		}
		if _, err := q.NpmInsertVersion(ctx, store.NpmInsertVersionParams{
			Repository: repository, PackageName: pkg.full, Version: version, TarballPath: path,
			Integrity: integrity, Shasum: shasum, ManifestJson: manifest.compact(),
		}); err != nil {
			return err
		}
		for _, tag := range java.tags.keys {
			if named, _ := java.tag(tag); named != version {
				continue
			}
			if err := q.NpmInsertDistTagIfAbsent(ctx, store.NpmInsertDistTagIfAbsentParams{
				Repository: repository, PackageName: pkg.full, Tag: tag, Version: version,
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil || contentHash == "" {
		return err
	}
	// The version is copied. Its content hash goes to the ledger; a failure
	// here loses only the hash, which the ledger reads from the Java service
	// again while the upstream is on.
	if err := contenthash.Record(ctx, h.d, who, contenthash.Entry{
		Repository: repository, Ecosystem: contenthash.NPM, Name: pkg.full, Version: version, Value: contentHash,
	}); err != nil {
		h.d.Log.Warn("npm: the content hash of a copied version was not recorded", "package", pkg.full, "version", version, "error", err)
	}
	return nil
}
