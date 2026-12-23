package oci

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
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

	"qits.wohlben.eu/qits-artifacts-goservice/internal/ingress"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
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
	read := r.Method == http.MethodGet || r.Method == http.MethodHead
	write := r.Method == http.MethodPost || r.Method == http.MethodPatch || r.Method == http.MethodPut
	resolved, repoType, ok := g.resolveRoute(w, r, rt, read)
	if !ok {
		return
	}
	if repoType == repositories.OCIMirror.Key {
		req := r
		if resolved.name != rt.name {
			c := r.Clone(r.Context())
			c.URL.Path = strings.Replace(r.URL.Path, "/v2/"+rt.name+"/", "/v2/"+resolved.name+"/", 1)
			c.URL.RawPath = ""
			req = c
		}
		switch {
		case !read:
			writeError(w, http.StatusMethodNotAllowed, "UNSUPPORTED", "mirror repositories are read-only", nil)
		case resolved.kind == v2.RouteNameManifest:
			g.readMirrorManifest(w, req, resolved)
		case resolved.kind == v2.RouteNameTags:
			g.listMirrorTags(w, req, resolved)
		case resolved.kind == v2.RouteNameBlob:
			g.readMirrorBlob(w, req, resolved)
		default:
			writeError(w, http.StatusMethodNotAllowed, "UNSUPPORTED", "mirror repositories are read-only", nil)
		}
		return
	}
	switch {
	case resolved.kind == v2.RouteNameManifest && read:
		g.readManifest(w, r, resolved)
	case resolved.kind == v2.RouteNameManifest && r.Method == http.MethodPut:
		g.putManifest(w, r, resolved)
	case resolved.kind == v2.RouteNameTags && r.Method == http.MethodGet:
		g.listTags(w, r, resolved)
	case resolved.kind == v2.RouteNameBlob && read:
		g.readBlob(w, r, resolved)
	case (resolved.kind == v2.RouteNameBlobUpload || resolved.kind == v2.RouteNameBlobUploadChunk) && write:
		g.upload(w, r, resolved)
	default:
		// The upload status GET, and distribution's own 405 for the rest.
		g.app.ServeHTTP(w, r)
	}
}

// resolveRoute validates the repository segment, enforces repository type
// (OCI_IMAGES or OCI_MIRROR), and normalizes Docker Hub single-segment images.
func (g *Registry) resolveRoute(w http.ResponseWriter, r *http.Request, rt route, read bool) (route, string, bool) {
	repository, image, ok := split(rt.name)
	if !ok {
		writeError(w, http.StatusBadRequest, "NAME_INVALID", "image references must be <repository>/<image>, e.g. qits/alpine", map[string]any{"name": rt.name})
		return route{}, "", false
	}
	_, repoType, err := repositories.FindAny(r.Context(), g.db, repository, repositories.OCIImages, repositories.OCIMirror)
	switch {
	case err == nil:
		if repoType.Key == repositories.OCIMirror.Key {
			rt.name = repository + "/" + g.normalizeMirrorImage(r.Context(), repository, image)
		}
		return rt, repoType.Key, true
	case errors.Is(err, repositories.ErrNotFound), errors.Is(err, repositories.ErrWrongType):
		writeError(w, http.StatusNotFound, "NAME_UNKNOWN",
			`no such image repository; create it with PUT /artifacts/api/repositories/`+repository+` {"type":"oci-images"}`,
			map[string]any{"name": rt.name})
		return route{}, "", false
	default:
		// Never 404 for a database that is away: the image would look gone.
		level := slog.LevelError
		if httpx.CallerGone(r, err) {
			level = slog.LevelDebug // the caller left; nothing is wrong here (qits-4800)
		}
		g.log.Log(r.Context(), level, "oci: could not read the repository row", "repository", repository, "error", err)
		w.Header().Set("Retry-After", "5")
		writeError(w, http.StatusServiceUnavailable, "UNAVAILABLE", "the registry's database could not be reached; retry", nil)
		return route{}, "", false
	}
}

// pusher reports whether the caller is a CI run: the only caller that
// publishes, so a HEAD of its is most likely the check before an upload.
func pusher(r *http.Request) bool {
	c := auth.ClaimsFrom(r.Context())
	return c != nil && c.HasRole(ingress.RoleCIRun)
}

// --- tags ---

// tagPage is the answer of the tag list.
type tagPage struct {
	Name string   `json:"name"`
	Tags []string `json:"tags"`
}

// listTags answers GET /v2/<name>/tags/list for a hosted (oci-images)
// repository: the tags in the store, nothing else. An image nobody pushed
// answers 200 with an empty list (a pact of qits-maintenance reads it so);
// distribution alone would answer 404 NAME_UNKNOWN. A mirror repository is
// answered by listMirrorTags instead (mirror_tags.go).
func (g *Registry) listTags(w http.ResponseWriter, r *http.Request, rt route) {
	limit, ok := tagLimit(w, r)
	if !ok {
		return
	}
	set := map[string]struct{}{}
	if !g.addLocalTags(w, r, rt, set) {
		return
	}
	writeTagPage(w, r, rt, set, limit)
}

// tagLimit reads the client's n: -1 when it gave none. A bad n is answered
// 400 here, and ok is false.
func tagLimit(w http.ResponseWriter, r *http.Request) (limit int, ok bool) {
	n := r.URL.Query().Get("n")
	if n == "" {
		return -1, true
	}
	parsed, err := strconv.Atoi(n)
	if err != nil || parsed < 0 {
		writeError(w, http.StatusBadRequest, "PAGINATION_NUMBER_INVALID", "invalid number of results requested", map[string]any{"n": n})
		return 0, false
	}
	return parsed, true
}

// addLocalTags adds the tags in the store under rt.name to set. A name the
// store does not know adds nothing. A store that cannot be read is answered
// 500 here, and the result is false.
func (g *Registry) addLocalTags(w http.ResponseWriter, r *http.Request, rt route, set map[string]struct{}) bool {
	ctx := r.Context()
	repo, err := g.repository(ctx, rt.name)
	if err != nil {
		return true
	}
	local, err := repo.Tags(ctx).All(ctx)
	var unknown distribution.ErrRepositoryUnknown
	if err != nil && !errors.As(err, &unknown) {
		g.log.Error("oci: could not list the tags", "name", rt.name, "error", err)
		writeError(w, http.StatusInternalServerError, "UNKNOWN", "the tags could not be listed", nil)
		return false
	}
	for _, t := range local {
		set[t] = struct{}{}
	}
	return true
}

// writeTagPage answers one page of the tags in set: sorted, after the
// client's last, at most limit of them (all for -1), with a Link to the
// next page when there is more.
func writeTagPage(w http.ResponseWriter, r *http.Request, rt route, set map[string]struct{}, limit int) {
	tags := make([]string, 0, len(set))
	last := r.URL.Query().Get("last")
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
