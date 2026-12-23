// Package pypi is the pull-through cache of PyPI (qits-4723), for pip and uv:
//
//	/artifacts/pypi/<repository>/simple/<project>/                         the project page: JSON (PEP 691) or HTML (PEP 503)
//	/artifacts/pypi/<repository>/files/<2>/<2>/<60>/<filename>             a file
//	/artifacts/pypi/<repository>/files/<2>/<2>/<60>/<filename>.metadata    its core metadata (PEP 658)
//
// GET and HEAD only. There is no list of all projects.
//
// The index URL for pip is .../artifacts/pypi/pypi/simple. The file URLs in a
// page are relative, so they also work behind a proxy that adds a path prefix.
//
// # Indexes
//
// A project page is fetched as JSON, reduced to what a client needs and kept
// in pypi_index as gzip. After PyPIIndexTTL it is asked for again with
// If-None-Match. When the upstream fails, the stored page is served. A 404 is
// an answer, not a failure: a project that PyPI removed is not served.
//
// # Files
//
// The hex segments are those of files.pythonhosted.org/packages/. A file is on
// the volume below the same path:
//
//	pypi/<repository>/files/<2>/<2>/<60>/<filename>
//
// It is immutable, and streamed while it is stored (internal/fill). This is
// no open proxy: only a file that a stored index named (pypi_file) is
// fetched, only from PyPIFilesUpstream, and only bytes with the sha256 of that
// index are served. Files go by last access, an index when none of its files
// is left (internal/mirror).
package pypi

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"

	"golang.org/x/sync/singleflight"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/fill"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/proxyhttp"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
)

// Mount is the family's path prefix.
const Mount = "/artifacts/pypi"

// indexFetches is how many project pages are read from the upstream at once.
const indexFetches = 8

// Family is this package's entry in internal/families.
func Family() app.Family { return app.Family{Name: "pypi", Register: Register} }

// Register registers the mounts. Reads need no role: the gate has already
// asked for a valid credential.
func Register(mux app.Mux, d *app.Deps) {
	h := &handler{
		d:        d,
		upstream: proxyhttp.NewClient(),
		fills:    fill.New(d.Files, d.Log, fill.Options{}),
		slots:    make(chan struct{}, indexFetches),
	}
	d.AtStop(h.fills.Shutdown)
	mux.Handle(Mount, h)
	mux.Handle(Mount+"/", h)
}

type handler struct {
	d        *app.Deps
	upstream *proxyhttp.Client
	fills    *fill.Filler
	indexes  singleflight.Group
	slots    chan struct{}
}

var (
	projectName = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9._-]*[A-Za-z0-9])?$`)
	separators  = regexp.MustCompile(`[-_.]+`)
	// filePath is a file below PyPIFilesUpstream. The name leaves room for
	// ".metadata" in a file name of 255 bytes.
	filePath = regexp.MustCompile(`^[0-9a-f]{2}/[0-9a-f]{2}/[0-9a-f]{60}/[A-Za-z0-9][A-Za-z0-9._+!-]{0,239}$`)
	sha256Of = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

const metadataSuffix = ".metadata"

// normalize is the one spelling of a project's name (PEP 503).
func normalize(project string) string {
	return strings.ToLower(separators.ReplaceAllString(project, "-"))
}

var errNotFound = errors.New("pypi: not found")

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		httpkit.Close(w)
		httpkit.Text(w, http.StatusMethodNotAllowed, "this is a read-only cache of PyPI")
		return
	}
	if err := h.route(w, r); err != nil {
		h.fail(w, r, err)
	}
}

func (h *handler) route(w http.ResponseWriter, r *http.Request) error {
	seg := httpkit.Segments(r) // artifacts, pypi, <repository>, simple|files, ...
	directory := strings.HasSuffix(r.URL.Path, "/")
	switch {
	case len(seg) == 5 && seg[3] == "simple" && projectName.MatchString(seg[4]):
		if err := h.find(r.Context(), seg[2]); err != nil {
			return err
		}
		return h.simple(w, r, seg[2], seg[4], directory)
	case len(seg) == 8 && seg[3] == "files" && !directory:
		if err := h.find(r.Context(), seg[2]); err != nil {
			return err
		}
		return h.file(w, r, seg[2], strings.Join(seg[4:], "/"))
	}
	return errNotFound
}

func (h *handler) find(ctx context.Context, repository string) error {
	_, err := repositories.Find(ctx, h.d.DB, repository, repositories.PyPIProxy)
	if errors.Is(err, repositories.ErrNotFound) || errors.Is(err, repositories.ErrWrongType) {
		return errNotFound
	}
	return err
}

func (h *handler) fail(w http.ResponseWriter, r *http.Request, err error) {
	var status *fill.StatusError
	switch {
	case errors.Is(err, errNotFound),
		errors.As(err, &status) && (status.Status == http.StatusNotFound || status.Status == http.StatusGone):
		httpkit.Text(w, http.StatusNotFound, "not found")
	case errors.Is(err, fill.ErrClosed):
		httpkit.Text(w, http.StatusServiceUnavailable, "the service is stopping")
	default:
		h.d.LogFailure(r, "pypi: a request failed", err)
		httpkit.Text(w, http.StatusBadGateway, "the cache could not get this from PyPI")
	}
}

// answered writes the one line per answer that shows what came from the cache.
func (h *handler) answered(repository, path string, origin fill.Origin) {
	h.d.Log.Info("pypi: answered", "repository", repository, "path", path, "origin", string(origin))
}
