// Package npm is the hosted npm registry: /artifacts/npm/<repository>/...
// (java-surface.md, Part 11). It answers as the Java service does.
//
// # Where things are
//
// A tarball is a file on the volume, in the layout npm clients know:
//
//	npm/<repository>/<name>/-/<name>-<version>.tgz
//	npm/<repository>/@<scope>/<name>/-/<name>-<version>.tgz
//
// Each tarball has a stored_file row (size, sha256, stored_at, accessed_at,
// publisher). Postgres holds the rest as metadata only: npm_version (the
// manifest as published, integrity, shasum), npm_dist_tag and
// npm_version_tombstone. A content hash goes to the ledger of
// internal/contenthash. A packument is built from the rows on every read;
// nothing is kept in memory between requests.
//
// # Two writers
//
// A publish stages the tarball, then writes the stored_file row, the version
// row and the tags in one transaction (files.Publish); the content hash is
// recorded after it (contenthash.Record), as in the Java service. The
// first writer of the tarball's path wins. Every write to a package first
// takes an advisory lock on the package for its transaction (NpmLockPackage),
// so the "latest only moves forward" rule reads and writes under one lock in
// both processes.
//
// # The Java service during the migration
//
// With the upstream on, a package is the union of what is here and what the
// Java service holds:
//   - A packument and the dist-tag list are merged on every read: the Java
//     versions and tags first, the local ones over them (upstream.go).
//   - A tarball that is not here is streamed from the Java service and
//     stored with its version row, so the next read is local.
//   - A publish and a dist-tag PUT read the Java packument first: a version
//     that is only there counts as published, and its latest tag counts for
//     the forward rule.
//   - A version that was deleted here (a tombstone) stays deleted: the Java
//     copy is hidden and not copied again.
//
// All calls to d.Upstream are in upstream.go.
//
// # For the GC, the purge, the explorer and the content-hash reads
//
// See api.go: lists with sizes and times, manifests and dist-tags for the
// keep closure, Delete (row, file, content hash and tombstone together).
// The content-hash reads get their facts through contenthash.Provide.
package npm

import (
	"errors"
	"net/http"
	"strconv"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/contenthash"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/ingress"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
)

// Mount is the family's path prefix. The family routes everything below it
// itself, as the Java service does with its own route table: the catch-all
// 404 and the 405 for DELETE are this package's to answer.
const Mount = "/artifacts/npm"

// Family is this package's entry in internal/families.
func Family() app.Family { return app.Family{Name: "npm", Register: Register} }

// Register registers the mount. Reads need no role: the gate has already
// asked for a valid credential.
func Register(mux app.Mux, d *app.Deps) {
	// Only a CI run publishes here. The guard refuses everyone else before
	// the route, in this family's body shape (Refuse).
	d.Guard.Claim(ingress.Surface{Prefix: Mount + "/", Methods: []string{http.MethodPut}, Refuse: Refuse})
	d.CountWith(repositories.NPMPackages.Key, counter(d))
	contenthash.Provide(contenthash.NPM, hashRegistry{})
	h := &registry{d: d}
	mux.Handle(Mount, h)
	mux.Handle(Mount+"/", h)
}

// Refuse is the body of a refused publish on this surface:
// {"error":"<sentence>"} as "application/json", without a charset.
func Refuse(w http.ResponseWriter, _ *http.Request, status int, message string) {
	body := errorBody(message)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// refusal is an answer with a status and a sentence. A handler returns it as
// an error; fail writes it.
type refusal struct {
	status  int
	message string
}

func (e *refusal) Error() string { return e.message }

func refuse(status int, message string) error { return &refusal{status, message} }

const jsonType = "application/json; charset=utf-8"

// sendJSON writes a JSON body with its length. A HEAD gets the headers only.
func sendJSON(w http.ResponseWriter, status int, body []byte) {
	w.Header().Set("Content-Type", jsonType)
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	_, _ = w.Write(body) // net/http drops the body of a HEAD
}

// send writes the family's error: {"error":"<message>"}.
func send(w http.ResponseWriter, status int, message string) {
	sendJSON(w, status, errorBody(message))
}

type registry struct{ d *app.Deps }

// fail answers err: a refusal as it is, anything else as the 500 of the
// Java service, with the cause in the log only.
func (h *registry) fail(w http.ResponseWriter, what string, err error) {
	var r *refusal
	if errors.As(err, &r) {
		send(w, r.status, r.message)
		return
	}
	h.d.Log.Error("npm: "+what+" failed", "error", err)
	send(w, http.StatusInternalServerError, "internal npm registry error")
}

// ServeHTTP is the route table of the Java service, in its order.
func (h *registry) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.EscapedPath()
	read := r.Method == http.MethodGet || r.Method == http.MethodHead
	var err error
	what := r.Method + " " + path
	switch {
	case r.Method == http.MethodGet && routeDistTags.MatchString(path):
		m := routeDistTags.FindStringSubmatch(path)
		err = h.distTags(w, r, m[1], m[2])
	case r.Method == http.MethodPut && routeDistTag.MatchString(path):
		m := routeDistTag.FindStringSubmatch(path)
		if err = h.putDistTag(w, r, m[1], m[2], m[3]); err != nil {
			httpkit.Close(w) // the body may not be read to its end
		}
	case read && routeTarball.MatchString(path):
		m := routeTarball.FindStringSubmatch(path)
		err = h.tarball(w, r, m[1], m[2], m[3])
	case read && routePackument.MatchString(path):
		m := routePackument.FindStringSubmatch(path)
		err = h.packument(w, r, m[1], m[2])
	case r.Method == http.MethodPut && routePackument.MatchString(path):
		m := routePackument.FindStringSubmatch(path)
		if err = h.publish(w, r, m[1], m[2]); err != nil {
			httpkit.Close(w)
		}
	case r.Method == http.MethodDelete:
		err = refuse(http.StatusMethodNotAllowed, "this registry does not implement unpublish")
	case read && routePing.MatchString(path):
		m := routePing.FindStringSubmatch(path)
		err = h.ping(w, r, m[1])
	default:
		err = refuse(http.StatusNotFound, "not a route this npm registry serves: "+path)
	}
	if err != nil && !errors.Is(err, errAnswered) {
		h.fail(w, what, err)
	}
}

// errAnswered: the handler wrote its own answer; write nothing more.
var errAnswered = errors.New("npm: answered")

// repository checks that name is an npm repository. Unknown, or of another
// type: the 404 of the Java service.
func (h *registry) repository(r *http.Request, name string) error {
	_, err := repositories.Find(r.Context(), h.d.DB, name, repositories.NPMPackages)
	if errors.Is(err, repositories.ErrNotFound) || errors.Is(err, repositories.ErrWrongType) {
		return refuse(http.StatusNotFound, "no such npm repository '"+name+
			`'; create it with PUT /artifacts/api/repositories/`+name+` {"type":"npm-packages"} (or "npm-proxy")`)
	}
	return err
}

// ping answers npm ping: {} for an npm repository.
func (h *registry) ping(w http.ResponseWriter, r *http.Request, repository string) error {
	if err := h.repository(r, repository); err != nil {
		return err
	}
	sendJSON(w, http.StatusOK, []byte("{}"))
	return nil
}
