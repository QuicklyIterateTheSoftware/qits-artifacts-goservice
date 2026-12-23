// Package gomod is the hosted Go module proxy: /artifacts/go/<repository>/...
// (java-surface.md, Part 12). It serves the GOPROXY protocol (@v/list,
// @v/<version>.info|.mod|.zip, @latest) and takes the PUT of one file per
// request. Only the hosted type lives here; the pull-through proxy and the
// checksum database belong to qits-mirror.
//
// # Where things are
//
// The bytes are files on the volume, in the layout the go command knows:
//
//	go/<repository>/<escaped module>/@v/<escaped version>.{info,mod,zip}
//
// "Escaped" is the wire form: an upper-case letter X is written "!x", so two
// names that differ only in case never share a file on any file system.
// Postgres holds metadata only: stored_file (size, digests, times) and this
// family's gomod_version and gomod_file, which hold the real-case names.
//
// # The rules that shape the code
//
//   - A version is visible when it has a mod row and a zip row. Until then
//     every read of it is 404 and it is in no list.
//   - Every write of a file takes the version's row lock (gomod_version, FOR
//     UPDATE) in the transaction that writes the file's rows. Two processes
//     on one volume and one database therefore see each other: a .mod and a
//     mismatched .zip sent at once end as one 201 and one 400.
//   - @v/list and @latest are built from rows on each read. Nothing is cached.

package gomod

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/contenthash"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/ingress"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/proxyhttp"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
)

// Mount is the family's path prefix.
const Mount = "/artifacts/go"

// Family is this package's entry in internal/families.
func Family() app.Family { return app.Family{Name: "gomod", Register: Register} }

// Register registers the mounts. Reads need no role: the gate has already
// asked for a valid credential.
func Register(mux app.Mux, d *app.Deps) {
	// Only a CI run publishes here. The guard refuses everyone else before
	// the route, in this family's body shape (Refuse).
	d.Guard.Claim(ingress.Surface{Prefix: Mount + "/", Methods: []string{http.MethodPut}, Refuse: Refuse})
	d.CountWith(repositories.GoModules.Key, func(ctx context.Context, repository string) (int64, int64, error) {
		row, err := d.Queries().GomodCount(ctx, repository)
		return row.Items, row.SizeBytes, err
	})
	// The content-hash reads ask this family which versions exist.
	contenthash.Provide(contenthash.Go, registry{})
	h := &handler{
		d:            d,
		upstream:     proxyhttp.NewClient(),
		heal:         proxyhttp.NewBreaker(d.Clock),
		inflightFile: make(map[string]*inflightResult),
		inflightDoc:  make(map[string]*inflightResult),
	}
	mux.Handle(Mount, h)
	mux.Handle(Mount+"/", h)
}

// Refuse is the body of a refused publish on this surface: plain text, the
// sentence and a newline.
var Refuse ingress.Refusal = ingress.RefusePlain

type handler struct {
	d            *app.Deps
	upstream     *proxyhttp.Client
	heal         *proxyhttp.Breaker
	mu           sync.Mutex
	inflightFile map[string]*inflightResult
	inflightDoc  map[string]*inflightResult
}

type inflightResult struct {
	done   chan struct{}
	status int
	msg    string
	ct     string
	cc     string
	body   []byte
}

var repositoryRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// ServeHTTP is the route table: GET, HEAD and PUT on <repository>/<tail>,
// 405 for every DELETE, 404 for the rest.
func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if rest, ok := strings.CutPrefix(r.URL.Path, Mount+"/"); ok {
		repository, tail, found := strings.Cut(rest, "/")
		if found && tail != "" && repositoryRE.MatchString(repository) {
			switch r.Method {
			case http.MethodGet, http.MethodHead:
				h.serve(w, r, repository, tail)
				return
			case http.MethodPut:
				h.publish(w, r, repository, tail)
				return
			}
		}
	}
	if r.Method == http.MethodDelete {
		fail(w, http.StatusMethodNotAllowed, "this go repository does not implement delete")
		return
	}
	fail(w, http.StatusNotFound, "not a route this go repository serves: "+r.URL.Path)
}

const (
	textType = "text/plain; charset=utf-8"
	jsonType = "application/json"

	noCache   = "no-cache"
	immutable = "public, max-age=31536000, immutable"
)

// fail writes an error of this family: plain text, no newline at the end.
// The go command prints the body, and reads 404 as "try the next proxy".
func fail(w http.ResponseWriter, status int, message string) {
	respond(w, status, textType, "", []byte(message))
}

// respond writes a small answer. A HEAD request gets the same headers; the
// server leaves the body out.
func respond(w http.ResponseWriter, status int, contentType, cacheControl string, body []byte) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	if cacheControl != "" {
		w.Header().Set("Cache-Control", cacheControl)
	}
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// modulePrefix is the platform's module prefix. A publish outside it is
// refused. Reads do not ask.
func (h *handler) modulePrefix() string { return h.d.Config.GoModulePrefix() }

// internal says whether the go-proxy keeps module to itself. The platform's
// own qits.<QITS_DOMAIN> stays internal beside another module prefix, so its
// names never go upstream.
func (h *handler) internal(module string) bool {
	prefix, domain := h.modulePrefix(), h.d.Config.Domain
	return prefix != "" && isUnder(module, prefix) || domain != "" && isUnder(module, "qits."+domain)
}

// repository answers the 404 for a repository that is absent or of another
// type, and the 500 for a database that did not answer.
func (h *handler) repository(w http.ResponseWriter, r *http.Request, name string) (repositories.Type, bool) {
	wants := []repositories.Type{repositories.GoModules, repositories.GoProxy}
	_, typ, err := repositories.FindAny(r.Context(), h.d.DB, name, wants...)
	switch {
	case err == nil:
		return typ, true
	case errors.Is(err, repositories.ErrNotFound), errors.Is(err, repositories.ErrWrongType):
		fail(w, http.StatusNotFound, "no such go repository '"+name+`'; create it with PUT /artifacts/api/repositories/`+name+` {"type":"go-modules"} (or "go-proxy")`)
	default:
		h.d.Fail(w, r, "go repository lookup", err)
	}
	return repositories.Type{}, false
}

// decodeModule reads a module path from its wire form. why is "" when it is valid.
func decodeModule(escaped string) (module, why string) {
	module, ok := Unescape(escaped)
	if !ok {
		return "", "invalid escaping"
	}
	return module, CheckModulePath(module)
}

// filePath is a file's place on the volume. The names are in the wire form.
func filePath(repository, escapedModule, escapedVersion, kind string) (string, error) {
	segments := append(strings.Split(escapedModule, "/"), "@v", escapedVersion+"."+kind)
	return repositories.Path(repositories.GoModules, repository, segments...)
}
