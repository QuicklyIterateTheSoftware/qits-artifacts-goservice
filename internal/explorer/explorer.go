// Package explorer is the browse API under /artifacts/api: the lists the
// landing app's artifacts pages and the CLI read, and the store summary
// (java-surface.md, 15.5 and 14.4).
//
// # Routes
//
// All are GET, for the four read roles (admin, agent, system, ci-run), and
// answer JSON with the Java service's field names and key order. No route
// pages. A repository that is not there is 404, one of another type is 400,
// both with {"message": ...}. An unknown image, package, coordinate, daemon
// or site in a good repository is 200 with an empty list.
//
// A name with slashes (an image, a scoped npm package, a docs site) may come
// with "/" or with "%2F": both name the same thing. Go's mux cannot put a
// wildcard with slashes in the middle of a pattern, so each such route is
// registered twice: the pattern of the API document (one segment), and a
// hidden catch-all for names with slashes. Both run the same handler, which
// reads the name from the path itself.
//
// # Where the figures come from
//
// Every list is read through the owning family's Go API (maven.ListFiles,
// npm.Packages, oci.Images, daemons.List, docs.Versions, apk.List, ...). This package
// reads no family table. Its two queries (queries/explorer.sql) read the
// shared stored_file table only. No request walks the volume.
//
// # Differences from the Java service
//
//   - The same bytes at two paths are two files here. "Counted once" means
//     files with the same SHA-256 count once, as the Java blob ids did.
//   - Store summary: orphanBytes is always 0. Here a file and its row are
//     written and deleted together, so there is no row-less blob to count.
//     Files without a row and OCI blobs that no manifest names are not
//     counted: finding them needs a walk of the volume.
//   - Store summary: diskTotalBytes is the sum of all stored_file rows (each
//     path counts: each is a file) plus ociUnionBytes.
//   - Store summary: a figure is the sum over the repositories of a type.
//     The Java service counted bytes shared by two repositories of one type
//     once. The seeded store has one repository per type.
//   - A Maven file whose path is not <group>/<artifact>/<version>/<file> is
//     not listed (only a copy from the retired Java service made one).
//   - Lists are in byte order where the Java service used the database's
//     collation.
package explorer

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/apigen"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-integrations-golib/apicall"
)

const base = "/artifacts/api/repositories/{repo}/"

// catchAll are the patterns for names with slashes. The API document has
// each of them as the one-segment pattern above.
var catchAll = []string{
	"GET " + base + "images/{rest...}",
	"GET " + base + "packages/{rest...}",
	"GET " + base + "maven-packages/{rest...}",
	"GET " + base + "docs/{rest...}",
}

// Family is this package's entry in internal/families.
func Family() app.Family {
	return app.Family{Name: "explorer", Register: Register, Hidden: catchAll}
}

// Register registers the operations of the API document, and the catch-alls
// for names with slashes, which the handlers of the operations serve.
func Register(mux app.Mux, d *app.Deps) {
	h := &handlers{d}
	served := map[apicall.Operation]http.Handler{}
	gate := func(op apicall.Operation, next http.Handler) http.Handler {
		served[op] = next
		if _, ok := names[op]; ok {
			next = named(op, next)
		}
		return d.Read(next)
	}
	wire := apicall.Options{NoNewline: true, PlainHTML: true, ContentLength: true}
	apigen.RegisterImageBrowseController(mux, h, gate, d.Failed, wire)
	apigen.RegisterPackageBrowseController(mux, h, gate, d.Failed, wire)
	apigen.RegisterMavenBrowseController(mux, h, gate, d.Failed, wire)
	apigen.RegisterDaemonBrowseController(mux, h, gate, d.Failed, wire)
	apigen.RegisterDocsBrowseController(mux, h, gate, d.Failed, wire)
	apigen.RegisterApkBrowseController(mux, h, gate, d.Failed, wire)
	apigen.RegisterStoreController(mux, h, gate, d.Failed, wire)

	mux.Handle("GET "+base+"images/{rest...}", d.Read(imageLists(served[apigen.OpListImageTagSummaries], served[apigen.OpListImageManifestSummaries])))
	mux.Handle("GET "+base+"packages/{rest...}", d.Read(named(apigen.OpListNpmVersionSummaries, served[apigen.OpListNpmVersionSummaries])))
	mux.Handle("GET "+base+"maven-packages/{rest...}", d.Read(named(apigen.OpListMavenVersionSummaries, served[apigen.OpListMavenVersionSummaries])))
	mux.Handle("GET "+base+"docs/{rest...}", d.Read(named(apigen.OpListDocsVersionSummaries, served[apigen.OpListDocsVersionSummaries])))
}

type handlers struct{ d *app.Deps }

// name is where an operation's path has a name: .../{repo}/<kind>/<name>/<suffix>.
type name struct{ kind, suffix, parameter string }

// names are the operations whose name may hold slashes.
var names = map[apicall.Operation]name{
	apigen.OpListImageTagSummaries:      {"images", "tags", "image"},
	apigen.OpListImageManifestSummaries: {"images", "manifests", "image"},
	apigen.OpListNpmVersionSummaries:    {"packages", "versions", "package"},
	apigen.OpListMavenVersionSummaries:  {"maven-packages", "versions", "coordinate"},
	apigen.OpListDocsVersionSummaries:   {"docs", "versions", "site"},
}

// named hands next the name of a route whose path is
// .../{repo}/<kind>/<name>/<suffix>. The name is everything between: it may
// hold slashes, written "/" or "%2F". The Java pattern is greedy, so
// "x/tags/tags" names the image "x/tags".
func named(op apicall.Operation, next http.Handler) http.Handler {
	n := names[op]
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tail, ok := tailOf(r, n.kind)
		if ok {
			tail, ok = strings.CutSuffix(tail, "/"+n.suffix)
		}
		name, valid := nameIn(tail)
		if !ok || !valid {
			http.NotFound(w, r)
			return
		}
		r.SetPathValue(n.parameter, name)
		next.ServeHTTP(w, r)
	})
}

// imageLists is the catch-all below images/: the tail ends in /tags or in
// /manifests, whose slash may be written "%2F" too.
func imageLists(tags, manifests http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tail, ok := tailOf(r, "images")
		name, valid := nameIn(tail)
		if ok && valid {
			for suffix, next := range map[string]http.Handler{"/tags": tags, "/manifests": manifests} {
				if image, ok := strings.CutSuffix(name, suffix); ok && image != "" {
					r.SetPathValue("image", image)
					next.ServeHTTP(w, r)
					return
				}
			}
		}
		http.NotFound(w, r)
	})
}

// tailOf is what follows the kind in the path as it was sent:
// /artifacts/api/repositories/<repo>/<kind>/<tail>.
func tailOf(r *http.Request, kind string) (string, bool) {
	_, after, _ := strings.Cut(strings.TrimPrefix(r.URL.EscapedPath(), "/artifacts/api/repositories/"), "/")
	return strings.CutPrefix(after, kind+"/")
}

// nameIn is tail without its escapes. No row holds a NUL byte, and the
// database refuses to be asked.
func nameIn(tail string) (string, bool) {
	name, err := url.PathUnescape(tail)
	return name, err == nil && name != "" && !strings.ContainsRune(name, 0)
}

// refusal is why a repository's list is not answered: there is no such
// repository, or it is of another type.
type refusal struct {
	missing bool
	why     apigen.Message
}

// repository checks that the repository is there and has the type the route
// lists.
func (h *handlers) repository(ctx context.Context, name string, want repositories.Type) (string, *refusal, error) {
	row, err := h.d.Queries().GetRepository(ctx, strings.ReplaceAll(name, "\x00", ""))
	switch {
	case err != nil && !errors.Is(err, pgx.ErrNoRows):
		// Never a 404: the repository would look gone while the database restarts.
		return "", nil, &app.Failure{What: "reading repository " + name, Err: err}
	case err != nil || row.Name != name:
		return "", &refusal{true, apigen.Message{Message: "No such artifacts repository: " + name}}, nil
	case row.Type != want.Key:
		is := repositories.Type{Key: row.Type}.Wire()
		return "", &refusal{false, apigen.Message{Message: "Repository '" + name + "' is " + is + ", not " + want.Wire()}}, nil
	}
	return name, nil, nil
}

func at(t time.Time) apigen.Instant { return httpkit.APIInstant(t) }

// optional is a time that may be null (accessedAt: never read).
func optional(t *time.Time) apigen.Instant { return httpkit.APIInstantOrNull(t) }
