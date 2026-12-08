// Package maven is the hosted Maven repository: /artifacts/maven/<repository>/...
// (java-surface.md, Part 10).
//
// It is a path store on the Maven 2 repository layout. Each file is one
// request; there is no session.
//
// # On the volume
//
//	/data/maven/<repository>/<group path>/<artifact>/<version>/<file>
//
// for example /data/maven/maven/eu/wohlben/qits/lib/1.0.0/lib-1.0.0.jar. That
// is the layout a Maven client knows, so a person finds a file by its
// coordinates. Each file has a stored_file row (size, digests, stored_at) and
// a maven_file row (its coordinates).
//
// # What is never stored
//
//   - maven-metadata.xml: built from the rows on every read (metadata.go).
//   - Checksum files (.md5, .sha1, .sha256, .sha512): answered from the
//     digests in the stored_file row. A checksum PUT is checked, then dropped.
//   - The client's own maven-metadata.xml PUT: read, dropped, answered 201.
//
// # Rules
//
//   - Release files and timestamped snapshot files are immutable: other
//     bytes at the same path answer 403, the same bytes again answer 201.
//   - A file in a -SNAPSHOT directory that is not a timestamped one (the
//     literal a-1.0-SNAPSHOT.jar) may be overwritten.
//   - Only a CI run publishes (the publish guard, before this package).
//
// # The migration
//
// While the Java service is configured (d.Upstream), a local miss asks it:
// a file is copied on its first read; a publish treats a file that is only
// in the Java store as present; maven-metadata.xml lists the versions of
// both stores. Every call to d.Upstream is in upstream.go. Copy (upstream.go)
// copies one file without a client read, for the backfill.
//
// # Content hashes
//
// The hash on a release pom PUT goes into the shared ledger
// (internal/contenthash). This family tells the ledger's read route which
// versions exist (hashRegistry in api.go).
//
// # For other families
//
// api.go is the Go API for the GC, the explorer, the purge and the
// content-hash reads.
package maven

import (
	"context"
	"net/http"
	"regexp"
	"strings"
	"unicode"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/contenthash"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/ingress"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

// Mount is the family's path prefix. The family routes everything below it
// itself, as the Java service does with its own route table: the catch-all
// 404 and the 405 for DELETE are this package's to answer.
const Mount = "/artifacts/maven"

// Family is this package's entry in internal/families.
func Family() app.Family { return app.Family{Name: "maven", Register: Register} }

// Register registers the mount. Reads need no role: the gate has already
// asked for a valid credential.
func Register(mux app.Mux, d *app.Deps) {
	// Only a CI run publishes here. The guard refuses everyone else before
	// the route, in this family's body shape (Refuse).
	d.Guard.Claim(ingress.Surface{Prefix: Mount + "/", Methods: []string{http.MethodPut}, Refuse: Refuse})
	// The repository list counts files, and the bytes of distinct contents.
	d.CountWith(repositories.MavenPackages.Key, func(ctx context.Context, repository string) (int64, int64, error) {
		row, err := store.New(d.DB).MavenRepositoryTotals(ctx, repository)
		return row.Files, row.Bytes, err
	})
	// The content-hash reads ask this family which versions exist.
	contenthash.Provide(contenthash.Maven, hashRegistry{})
	h := &handler{d: d}
	mux.Handle(Mount, h)
	mux.Handle(Mount+"/", h)
}

// Refuse is the body of a refused publish on this surface: plain text, the
// sentence and a newline.
var Refuse ingress.Refusal = ingress.RefusePlain

type handler struct{ d *app.Deps }

// route is the Java service's route: a repository name, then a path that is
// not empty.
var route = regexp.MustCompile(`^` + Mount + `/([a-z0-9][a-z0-9._-]{0,63})/(.+)$`)

// ServeHTTP is the route table: HEAD, GET and PUT on a repository path;
// DELETE is 405; everything else under the mount is a plain-text 404.
func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if m := route.FindStringSubmatch(path); m != nil {
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			h.serve(w, r, m[1], m[2])
			return
		case http.MethodPut:
			h.deploy(w, r, m[1], m[2])
			return
		}
	}
	if r.Method == http.MethodDelete {
		httpkit.Text(w, http.StatusMethodNotAllowed, "this maven repository does not implement undeploy")
		return
	}
	httpkit.Text(w, http.StatusNotFound, "not a route this maven repository serves: "+path)
}

// repository checks that name is a maven-packages repository. It answers
// the 404 itself. A database failure is a 500, never a 404: a client caches
// "no such repository".
func (h *handler) repository(w http.ResponseWriter, r *http.Request, name string) bool {
	_, err := repositories.Find(r.Context(), h.d.DB, name, repositories.MavenPackages)
	switch err {
	case nil:
		return true
	case repositories.ErrNotFound, repositories.ErrWrongType:
		httpkit.Text(w, http.StatusNotFound, "no such maven repository '"+name+
			`'; create it with PUT /artifacts/api/repositories/`+name+` {"type":"maven-packages"} (or "maven-proxy")`)
	default:
		h.fail(w, "repository lookup", err)
	}
	return false
}

// VolumePath is where a repository-relative path lives on the volume:
// maven/<repository>/<path>. It returns blobfs.ErrBadPath for a path that
// is not safe as a file path (an empty or dot segment, a control character).
func VolumePath(repository, relPath string) (string, error) {
	return repositories.Path(repositories.MavenPackages, repository, strings.Split(relPath, "/")...)
}

// causeLimit is how much of an unexpected failure a client is told.
const causeLimit = 400

// fail logs err and answers the Java service's 500: the fixed prefix and
// the cause on one line, clipped. A Maven client prints this line into the
// failing build's output.
func (h *handler) fail(w http.ResponseWriter, what string, err error) {
	h.d.Log.Error("maven: "+what+" failed", "error", err)
	line := []rune(strings.Join(strings.FieldsFunc(err.Error(), unicode.IsSpace), " "))
	if len(line) > causeLimit {
		line = append(line[:causeLimit], '…')
	}
	httpkit.Text(w, http.StatusInternalServerError, "internal maven repository error: "+string(line))
}
