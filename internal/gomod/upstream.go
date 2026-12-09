package gomod

// Every call to the Java service is in this file. When the migration is
// over, delete it and its four call sites: list, latest, file (serve.go) and
// publish (publish.go).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/contenthash"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
)

// upstreamMark is the value of the X-Qits-Upstream header on an answer that
// came from the Java service.
const upstreamMark = "java"

// maxListBytes caps a @v/list read from the Java service.
const maxListBytes = 4 << 20

// coordinate names one version: decoded, and in the wire form.
type coordinate struct {
	repository, module, version   string
	escapedModule, escapedVersion string
}

func (c coordinate) base() string {
	return Mount + "/" + c.repository + "/" + c.escapedModule + "/@v/" + c.escapedVersion
}

// upstreamFailed answers a read whose result depends on the Java service
// when that service did not answer. It is a 502, never a 404: the go
// command reads 404 as "this version does not exist".
func (h *handler) upstreamFailed(w http.ResponseWriter, err error) {
	h.d.Log.Warn("go: the Java artifact service could not answer", "error", err)
	var differs *differsError
	if errors.As(err, &differs) {
		fail(w, http.StatusInternalServerError, differs.Error())
		return
	}
	fail(w, http.StatusBadGateway, "the Java artifact service could not answer this request")
}

// publishCheckFailed answers a publish that had to ask the Java service
// whether the version is there, and could not. It fails closed: a version
// is immutable, so the publish must not go ahead without the answer.
func (h *handler) publishCheckFailed(w http.ResponseWriter, c coordinate, err error) {
	h.d.Log.Warn("go: a publish could not ask the Java artifact service", "module", c.module, "version", c.version, "error", err)
	httpkit.Close(w)
	fail(w, http.StatusBadGateway, "cannot tell whether "+c.module+"@"+c.version+
		" is already in the Java artifact service: it did not answer. Nothing was stored; try again later.")
}

// small reads one small document from the Java service into memory.
func (h *handler) small(ctx context.Context, who upstream.Caller, path string, max int64) ([]byte, http.Header, error) {
	got, err := h.d.Upstream.Fetch(ctx, who, path, blobfs.WriteOptions{MaxBytes: max})
	if err != nil {
		return nil, nil, err
	}
	defer got.Temp.Discard()
	f, err := got.Temp.Open()
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(f)
	return raw, got.Header, err
}

// absent says whether the error means "the Java service is off or does not
// have it". Every other error means "cannot tell".
func absent(err error) bool {
	return errors.Is(err, upstream.ErrOff) || errors.Is(err, upstream.ErrNotFound)
}

// upstreamList reads the Java store's @v/list. answered is false when the
// upstream is off or has no published version of the module.
func (h *handler) upstreamList(r *http.Request, repository, escapedModule string) (versions []Version, answered bool, err error) {
	raw, _, err := h.small(upstream.Listing(r.Context()), upstream.CallerOf(r), Mount+"/"+repository+"/"+escapedModule+"/@v/list", maxListBytes)
	if absent(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		v, ok := ParseVersion(line)
		if !ok {
			// Not a version list (a login page, say).
			return nil, false, fmt.Errorf("%w: its @v/list holds a line that is no version", upstream.ErrBroken)
		}
		versions = append(versions, v)
	}
	return versions, true, nil
}

// upstreamLatest reads the Java store's @latest: its choice and the body.
func (h *handler) upstreamLatest(r *http.Request, repository, escapedModule string) (v Version, body []byte, answered bool, err error) {
	body, _, err = h.small(upstream.Listing(r.Context()), upstream.CallerOf(r), Mount+"/"+repository+"/"+escapedModule+"/@latest", MaxInfoBytes)
	if absent(err) {
		return Version{}, nil, false, nil
	}
	if err != nil {
		return Version{}, nil, false, err
	}
	var info struct{ Version string }
	if json.Unmarshal(body, &info) == nil {
		if v, ok := ParseVersion(info.Version); ok {
			return v, body, true, nil
		}
	}
	return Version{}, nil, false, fmt.Errorf("%w: its @latest names no version", upstream.ErrBroken)
}

// upstreamHas says whether the Java store has the version published, within
// the short timeout. An error means "cannot tell": the caller must not read
// it as "absent".
func (h *handler) upstreamHas(ctx context.Context, who upstream.Caller, c coordinate) (bool, error) {
	// A .mod answers 200 there only when the version is visible.
	there, _, err := h.d.Upstream.Exists(upstream.Bounded(ctx), who, c.base()+".mod")
	return there, err
}

// differsError: this store and the Java store hold different bytes for one file.
type differsError struct{ what string }

func (e *differsError) Error() string {
	return e.what + " differs between this store and the Java artifact service"
}

// copyVersion copies one version from the Java service: its .mod, its .zip,
// its .info when one was published there (else the time of its derived
// .info). After it the version is visible here. The content hash is not
// copied here: internal/contenthash asks the Java ledger itself on a read,
// and CopyVersion copies it.
// upstream.ErrOff and upstream.ErrNotFound mean there is nothing to copy.
// fetched counts the bytes of the files read from the Java service.
//
// Two copies of one version at once are safe: both fetch, the first writer
// of each file wins, the second finds the same bytes.
func (h *handler) copyVersion(ctx context.Context, who upstream.Caller, c coordinate) (fetched int64, err error) {
	up := h.d.Upstream
	mod, err := up.Fetch(ctx, who, c.base()+".mod", blobfs.WriteOptions{MaxBytes: MaxModBytes})
	if err != nil {
		return fetched, err
	}
	defer mod.Temp.Discard()
	fetched += mod.Temp.Size()
	zip, err := up.Fetch(ctx, who, c.base()+".zip", blobfs.WriteOptions{MaxBytes: h.d.Config.Limits.GoZip})
	if err != nil {
		return fetched, err
	}
	defer zip.Temp.Discard()
	fetched += zip.Temp.Size()
	info, err := up.Fetch(ctx, who, c.base()+".info", blobfs.WriteOptions{MaxBytes: MaxInfoBytes})
	if err != nil {
		return fetched, err
	}
	defer info.Temp.Discard()
	fetched += info.Temp.Size()

	// The Java service sends an ETag only for an .info that was published.
	// Without one the .info is derived from the time its zip landed: keep
	// that time, so the .info derived here has the same bytes.
	var zipTime *time.Time
	infoPublished := info.Header.Get("ETag") != ""
	if !infoPublished {
		if f, err := info.Temp.Open(); err == nil {
			var doc struct{ Time time.Time }
			if json.NewDecoder(f).Decode(&doc) == nil && !doc.Time.IsZero() {
				zipTime = &doc.Time
			}
			f.Close()
		}
	}
	// The cross-file check below needs the SHA-256 of the zip's go.mod.
	zf, err := zip.Temp.Open()
	if err != nil {
		return fetched, err
	}
	goModSHA256, err := readZip(c.module, c.version, zf, false)
	zf.Close()
	if err != nil {
		return fetched, fmt.Errorf("%w: the zip of %s@%s: %v", upstream.ErrBroken, c.module, c.version, err)
	}
	// Check before anything is stored: a stored .mod that does not match its
	// zip would refuse every later copy, also a correct one.
	if goModSHA256 != "" && goModSHA256 != mod.Temp.SHA256() {
		return fetched, fmt.Errorf("%w: the .mod of %s@%s differs from the go.mod in its zip", upstream.ErrBroken, c.module, c.version)
	}

	if err := h.d.Queries().GomodEnsureVersion(ctx, store.GomodEnsureVersionParams{Repository: c.repository, ModulePath: c.module, Version: c.version}); err != nil {
		return fetched, err
	}
	put := func(kind string, temp *blobfs.Temp, f newFile) error {
		f.coordinate, f.kind, f.source = c, kind, files.SourceUpstream
		outcome, err := h.store(ctx, temp, f)
		switch {
		case errors.Is(err, errCrossFile):
			return &differsError{"the go.mod of " + c.module + "@" + c.version}
		case err != nil:
			return err
		case outcome == files.Different:
			return &differsError{"the ." + kind + " of " + c.module + "@" + c.version}
		}
		return nil
	}
	if err := put(KindMod, mod.Temp, newFile{}); err != nil {
		return fetched, err
	}
	if err := put(KindZip, zip.Temp, newFile{goModSHA256: goModSHA256, createdAt: zipTime}); err != nil {
		return fetched, err
	}
	if infoPublished {
		return fetched, put(KindInfo, info.Temp, newFile{})
	}
	return fetched, nil
}

// CopyVersion copies one version of a module from the Java service into
// this store without a client read: .mod, .zip, the .info when one was
// published there, and the content hash. It is the copy of the read path
// (copyVersion). module and version are in their real case, not escaped.
//
// copied is false and err is nil when the version is here already; then
// only a missing content hash is read from the Java service. bytes counts
// the files fetched in this call.
//
// The Java service does not have the version: an error that wraps
// upstream.ErrNotFound. The upstream is off: upstream.ErrOff. A broken body
// wraps upstream.ErrBroken, and the version does not become visible here.
func CopyVersion(ctx context.Context, d *app.Deps, who upstream.Caller, repository, module, version string) (copied bool, bytes int64, err error) {
	h := &handler{d: d}
	if _, err := repositories.Find(ctx, d.DB, repository, repositories.GoModules); err != nil {
		return false, 0, err
	}
	if why := CheckModulePath(module); why != "" {
		return false, 0, fmt.Errorf("gomod: invalid module path %s: %s", module, why)
	}
	if _, canonical := ParseVersion(version); !canonical {
		return false, 0, fmt.Errorf("gomod: invalid version %s: not a canonical semantic version", version)
	}
	// The hash ledger of this ecosystem covers one repository.
	hash := func() error {
		if repository != contenthash.RepositoryOf(contenthash.Go) {
			return nil
		}
		return contenthash.Adopt(ctx, d, who, contenthash.Go, module, version)
	}
	rows, err := d.Queries().GomodFilesOfVersion(ctx, store.GomodFilesOfVersionParams{Repository: repository, ModulePath: module, Version: version})
	if err != nil {
		return false, 0, err
	}
	if visible(kindsOf(rows)) {
		return false, 0, hash()
	}
	if !d.Upstream.Enabled() {
		return false, 0, upstream.ErrOff
	}
	bytes, err = h.copyVersion(ctx, who, coordinate{repository, module, version, Escape(module), Escape(version)})
	if err != nil {
		return false, bytes, err
	}
	return true, bytes, hash()
}

// cacheOf is the Cache-Control of a list or @latest: no-cache, or no-store
// when the answer is this store's alone (upstream.MarkLocalOnly).
func cacheOf(w http.ResponseWriter) string {
	if w.Header().Get(upstream.Header) == "unavailable" {
		return "no-store"
	}
	return noCache
}
