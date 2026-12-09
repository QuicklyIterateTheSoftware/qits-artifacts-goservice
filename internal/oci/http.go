package oci

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/distribution/distribution/v3"
	v2 "github.com/distribution/distribution/v3/registry/api/v2"
	"github.com/gorilla/mux"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/ingress"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
	"qits.wohlben.eu/qits-integrations-golib/auth"
)

// route is what a /v2/ request addresses.
type route struct {
	kind string // v2.RouteNameBase, ...Manifest, ...Tags, ...Blob, ...BlobUpload, ...BlobUploadChunk, ...Catalog
	name string // <repository>/<image>
	ref  string // tag or digest of a manifest route
	dgst string // digest of a blob route
	uuid string // upload session
}

// v2Router is distribution's own router, so a name with slashes is cut the
// same way here and in its handler.
var v2Router = v2.Router()

func parseRoute(r *http.Request) (route, bool) {
	var m mux.RouteMatch
	if !v2Router.Match(r, &m) || m.Route == nil {
		return route{}, false
	}
	return route{kind: m.Route.GetName(), name: m.Vars["name"], ref: m.Vars["reference"], dgst: m.Vars["digest"], uuid: m.Vars["uuid"]}, true
}

// writeError answers in the registry's error envelope. detail is left out
// when empty.
func writeError(w http.ResponseWriter, status int, code, message string, detail map[string]any) {
	type item struct {
		Code    string         `json:"code"`
		Message string         `json:"message"`
		Detail  map[string]any `json:"detail,omitempty"`
	}
	body, _ := json.Marshal(struct {
		Errors []item `json:"errors"`
	}{[]item{{code, message, detail}}})
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Docker-Distribution-Api-Version", "registry/2.0")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// ServeHTTP is the front of the registry. It answers what the platform
// answers differently from distribution, and passes the rest on.
func (g *Registry) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == Mount {
		// "/v2" is the version check too, as in the Java service.
		c := r.Clone(r.Context())
		c.URL.Path, c.URL.RawPath = Mount+"/", ""
		r = c
	}
	// Nothing is deleted over the wire: tags and manifests go only through
	// the GC (Collect), which reads the pins. The publish guard does not
	// cover DELETE, so distribution's own delete routes must not be reached.
	if r.Method == http.MethodDelete {
		writeError(w, http.StatusMethodNotAllowed, "UNSUPPORTED", "this registry does not implement deletion", nil)
		return
	}
	rt, ok := parseRoute(r)
	if !ok || rt.kind == v2.RouteNameCatalog {
		// No catalog, as in the Java service: the explorer API lists images.
		writeError(w, http.StatusNotFound, "UNSUPPORTED", "not a route this registry serves", map[string]any{"path": r.URL.Path})
		return
	}
	if rt.kind == v2.RouteNameBase {
		g.app.ServeHTTP(w, r)
		return
	}
	repository, _, ok := split(rt.name)
	if !ok {
		writeError(w, http.StatusBadRequest, "NAME_INVALID", "image references must be <repository>/<image>, e.g. qits/alpine", map[string]any{"name": rt.name})
		return
	}
	if !g.repositoryExists(w, r, repository, rt.name) {
		return
	}
	read := r.Method == http.MethodGet || r.Method == http.MethodHead
	write := r.Method == http.MethodPost || r.Method == http.MethodPatch || r.Method == http.MethodPut
	switch {
	case rt.kind == v2.RouteNameManifest && read:
		g.readManifest(w, r, rt)
	case rt.kind == v2.RouteNameManifest && r.Method == http.MethodPut:
		g.putManifest(w, r, rt)
	case rt.kind == v2.RouteNameTags && r.Method == http.MethodGet:
		g.listTags(w, r, rt)
	case rt.kind == v2.RouteNameBlob && read:
		g.readBlob(w, r, rt)
	case (rt.kind == v2.RouteNameBlobUpload || rt.kind == v2.RouteNameBlobUploadChunk) && write:
		g.upload(w, r, rt)
	default:
		// The upload status GET, and distribution's own 405 for the rest.
		g.app.ServeHTTP(w, r)
	}
}

// repositoryExists checks that the first part of the name is a repository
// of type OCI_IMAGES. A push never makes one. It answers the refusal itself.
func (g *Registry) repositoryExists(w http.ResponseWriter, r *http.Request, repository, name string) bool {
	_, err := repositories.Find(r.Context(), g.db, repository, repositories.OCIImages)
	switch {
	case err == nil:
		return true
	case errors.Is(err, repositories.ErrNotFound), errors.Is(err, repositories.ErrWrongType):
		writeError(w, http.StatusNotFound, "NAME_UNKNOWN",
			`no such image repository; create it with PUT /artifacts/api/repositories/`+repository+` {"type":"oci-images"}`,
			map[string]any{"name": name})
	default:
		// Never 404 for a database that is away: the image would look gone.
		g.log.Error("oci: could not read the repository row", "repository", repository, "error", err)
		w.Header().Set("Retry-After", "5")
		writeError(w, http.StatusServiceUnavailable, "UNAVAILABLE", "the registry's database could not be reached; retry", nil)
	}
	return false
}

// pusher reports whether the caller is a CI run: the only caller that
// publishes, so a HEAD of its is most likely the check before an upload.
func pusher(r *http.Request) bool {
	c := auth.ClaimsFrom(r.Context())
	return c != nil && c.HasRole(ingress.RoleCIRun)
}

// upstreamError answers a failed read from the Java service. A read that
// misses here while the Java service cannot be asked is not a 404: the
// caller must not take the image for absent.
func (g *Registry) upstreamError(w http.ResponseWriter, r *http.Request, err error) {
	g.log.Warn("oci: a local miss could not be answered by the Java service", "path", r.URL.Path, "error", err)
	var se *upstream.StatusError
	var tooLarge *blobfs.TooLargeError
	switch {
	case errors.As(err, &se) && se.Status == http.StatusUnauthorized:
		writeError(w, se.Status, "UNAUTHORIZED", "the Java artifact service refused this credential", nil)
	case errors.As(err, &se) && se.Status == http.StatusForbidden:
		writeError(w, se.Status, "DENIED", "the Java artifact service refused this credential", nil)
	case errors.As(err, &tooLarge):
		writeError(w, http.StatusBadGateway, "SIZE_INVALID", "the Java artifact service holds this under a size this registry does not take", nil)
	default:
		writeError(w, http.StatusBadGateway, "UNAVAILABLE", "this registry has no copy yet, and the Java artifact service could not answer", nil)
	}
}

// --- tags ---

// tagPage is one page of the Java service's tag list.
type tagPage struct {
	Name string   `json:"name"`
	Tags []string `json:"tags"`
}

// upstreamTagPage is the page size asked of the Java service (its maximum).
const upstreamTagPage = 1000

// listTags answers GET /v2/<name>/tags/list: the tags in the store, joined
// with the Java service's while it is the upstream. An image nobody pushed
// answers 200 with an empty list (a pact of qits-maintenance reads it so);
// distribution alone would answer 404 NAME_UNKNOWN.
func (g *Registry) listTags(w http.ResponseWriter, r *http.Request, rt route) {
	q := r.URL.Query()
	limit := -1
	if n := q.Get("n"); n != "" {
		parsed, err := strconv.Atoi(n)
		if err != nil || parsed < 0 {
			writeError(w, http.StatusBadRequest, "PAGINATION_NUMBER_INVALID", "invalid number of results requested", map[string]any{"n": n})
			return
		}
		limit = parsed
	}
	ctx := r.Context()
	set := map[string]struct{}{}
	repo, err := g.repository(ctx, rt.name)
	if err == nil {
		local, err := repo.Tags(ctx).All(ctx)
		var unknown distribution.ErrRepositoryUnknown
		if err != nil && !errors.As(err, &unknown) {
			g.log.Error("oci: could not list the tags", "name", rt.name, "error", err)
			writeError(w, http.StatusInternalServerError, "UNKNOWN", "the tags could not be listed", nil)
			return
		}
		for _, t := range local {
			set[t] = struct{}{}
		}
	}
	if g.up.Enabled() {
		held := len(set)
		theirs := map[string]struct{}{}
		listing := upstream.Listing(ctx)
		last := ""
		for range 1000 { // a bound, not a rule: a million tags
			var page tagPage
			path := "/v2/" + rt.name + "/tags/list?n=" + strconv.Itoa(upstreamTagPage)
			if last != "" {
				path += "&last=" + url.QueryEscape(last)
			}
			err := g.up.GetJSON(listing, upstream.CallerOf(r), path, 4<<20, &page)
			if errors.Is(err, upstream.ErrNotFound) || errors.Is(err, upstream.ErrOff) {
				break
			}
			if err != nil && held > 0 && upstream.Outage(err) {
				// The Java service failed: the tags held here alone.
				g.log.Warn("oci: the Java service failed; the tag list names this store's tags only", "name", rt.name, "error", err)
				upstream.MarkLocalOnly(w)
				clear(theirs)
				break
			}
			if err != nil {
				// Half a list would read as "these are all the tags".
				g.upstreamError(w, r, err)
				return
			}
			for _, t := range page.Tags {
				theirs[t] = struct{}{}
			}
			if len(page.Tags) < upstreamTagPage {
				break
			}
			last = page.Tags[len(page.Tags)-1]
		}
		for t := range theirs {
			set[t] = struct{}{}
		}
	}
	tags := make([]string, 0, len(set))
	last := q.Get("last")
	for t := range set {
		if t > last {
			tags = append(tags, t)
		}
	}
	sort.Strings(tags)
	more := false
	if limit >= 0 && len(tags) > limit {
		tags, more = tags[:limit], limit > 0
	}
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Docker-Distribution-Api-Version", "registry/2.0")
	if more {
		next := url.Values{"n": {strconv.Itoa(limit)}, "last": {tags[len(tags)-1]}}
		h.Set("Link", "</v2/"+rt.name+"/tags/list?"+next.Encode()+`>; rel="next"`)
	}
	_ = json.NewEncoder(w).Encode(tagPage{Name: rt.name, Tags: tags})
}

// --- response writers ---

// statusWriter notes the status of an answer. Never put it in front of a
// blob GET: it would hide the server's sendfile path (see fileWriter).
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (s *statusWriter) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusWriter) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return s.ResponseWriter.Write(b)
}

func (s *statusWriter) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// heldWriter keeps an answer back until the caller lets it go: a manifest
// PUT is only a success once its rows are written. The answers of that
// route are small (headers, or an error body).
type heldWriter struct {
	http.ResponseWriter
	status int
	body   []byte
}

func (h *heldWriter) WriteHeader(code int) {
	if h.status == 0 {
		h.status = code
	}
}

func (h *heldWriter) Write(b []byte) (int, error) {
	if h.status == 0 {
		h.status = http.StatusOK
	}
	h.body = append(h.body, b...)
	return len(b), nil
}

func (h *heldWriter) Unwrap() http.ResponseWriter { return h.ResponseWriter }

// release sends what was held.
func (h *heldWriter) release() {
	if h.status == 0 {
		h.status = http.StatusOK
	}
	h.ResponseWriter.WriteHeader(h.status)
	_, _ = h.ResponseWriter.Write(h.body)
}

// sendChunk is how much of a blob goes out under one write deadline.
const sendChunk = 4 << 20

// fileWriter is the writer of a blob GET. Distribution serves a blob with
// http.ServeContent from the open file; on a plain connection the server
// then lets the kernel copy the bytes (sendfile), if the writer it gets has
// the server's ReadFrom. The service's middleware wraps the writer and
// hides it, so fileWriter sends status and headers through the wrappers and
// the file straight to the server's writer.
//
// It also keeps the download stall timeout: each chunk of the file, and
// each write on a connection without sendfile (TLS), must go out within
// stall, or the client loses the connection.
type fileWriter struct {
	http.ResponseWriter
	to    io.ReaderFrom // the server's writer; nil when it has no ReadFrom
	rc    *http.ResponseController
	stall time.Duration
}

func newFileWriter(w http.ResponseWriter, stall time.Duration) *fileWriter {
	f := &fileWriter{ResponseWriter: w, rc: http.NewResponseController(w), stall: stall}
	for cur := w; ; {
		if rf, ok := cur.(io.ReaderFrom); ok {
			f.to = rf
			break
		}
		u, ok := cur.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			break
		}
		cur = u.Unwrap()
	}
	return f
}

func (f *fileWriter) Unwrap() http.ResponseWriter { return f.ResponseWriter }

func (f *fileWriter) deadline() {
	if f.stall > 0 {
		_ = f.rc.SetWriteDeadline(time.Now().Add(f.stall))
	}
}

func (f *fileWriter) Write(b []byte) (int, error) {
	f.deadline()
	return f.ResponseWriter.Write(b)
}

// ReadFrom gets the file from http.ServeContent as an *io.LimitedReader
// around the *os.File. Each chunk is handed on in that same shape, which is
// the one the server turns into sendfile.
func (f *fileWriter) ReadFrom(src io.Reader) (int64, error) {
	if f.to == nil {
		return io.Copy(struct{ io.Writer }{f}, src)
	}
	lr, ok := src.(*io.LimitedReader)
	if !ok {
		f.deadline()
		return f.to.ReadFrom(src)
	}
	file, ok := lr.R.(*os.File)
	if !ok {
		return io.Copy(struct{ io.Writer }{f}, src)
	}
	if f.stall > 0 {
		defer func() { _ = f.rc.SetWriteDeadline(time.Time{}) }()
	}
	var total int64
	for lr.N > 0 {
		n := min(lr.N, sendChunk)
		f.deadline()
		sent, err := f.to.ReadFrom(&io.LimitedReader{R: file, N: n})
		total += sent
		lr.N -= sent
		if err != nil {
			return total, err
		}
		if sent < n {
			break // the file ended early; ServeContent reports it
		}
	}
	return total, nil
}

// manifestTypes are the four media types the registry stores. A manifest
// read is given all of them as its Accept header: the stored type is always
// served, as in the Java service, which ignores Accept. Distribution alone
// answers 404 for an OCI manifest when the client did not list its type,
// and platform clients (qits-ci, qits-bootstrap) send no Accept.
var manifestTypes = strings.Join([]string{
	"application/vnd.oci.image.manifest.v1+json",
	"application/vnd.oci.image.index.v1+json",
	"application/vnd.docker.distribution.manifest.v2+json",
	"application/vnd.docker.distribution.manifest.list.v2+json",
}, ", ")
