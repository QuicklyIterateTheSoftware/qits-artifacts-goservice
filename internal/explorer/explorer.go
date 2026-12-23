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
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
)

const base = "/artifacts/api/repositories/{repo}/"

// Routes are the explorer's reads, as the API document has them. All take
// the four read roles.
var Routes = []string{
	"GET " + base + "images",
	"GET " + base + "images/{image}/tags",
	"GET " + base + "images/{image}/manifests",
	"GET " + base + "packages",
	"GET " + base + "packages/{package}/versions",
	"GET " + base + "maven-packages",
	"GET " + base + "maven-packages/{coordinate}/versions",
	"GET " + base + "daemons",
	"GET " + base + "daemons/{daemon}/versions",
	"GET " + base + "docs",
	"GET " + base + "docs/{site}/versions",
	"GET " + base + "apks",
	"GET " + base + "apks/{apk}/versions",
	"GET /artifacts/api/store/summary",
}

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

// Register registers the routes.
func Register(mux app.Mux, d *app.Deps) {
	h := &handlers{d}
	route := func(pattern string, serve http.HandlerFunc) { mux.Handle(pattern, d.Read(serve)) }

	route("GET "+base+"images", h.images)
	route("GET "+base+"images/{image}/tags", h.named("images", "tags", h.tags))
	route("GET "+base+"images/{image}/manifests", h.named("images", "manifests", h.manifests))
	route("GET "+base+"images/{rest...}", h.named("images", "", h.imageLists))

	route("GET "+base+"packages", h.npmPackages)
	route("GET "+base+"packages/{package}/versions", h.named("packages", "versions", h.npmVersions))
	route("GET "+base+"packages/{rest...}", h.named("packages", "versions", h.npmVersions))

	route("GET "+base+"maven-packages", h.mavenPackages)
	route("GET "+base+"maven-packages/{coordinate}/versions", h.named("maven-packages", "versions", h.mavenVersions))
	route("GET "+base+"maven-packages/{rest...}", h.named("maven-packages", "versions", h.mavenVersions))

	route("GET "+base+"daemons", h.daemons)
	route("GET "+base+"daemons/{daemon}/versions", func(w http.ResponseWriter, r *http.Request) {
		h.daemonVersions(w, r, strings.ReplaceAll(r.PathValue("daemon"), "\x00", "?")) // "?" is in no daemon name
	})

	route("GET "+base+"docs", h.docsSites)
	route("GET "+base+"docs/{site}/versions", h.named("docs", "versions", h.docsVersions))
	route("GET "+base+"docs/{rest...}", h.named("docs", "versions", h.docsVersions))

	route("GET "+base+"apks", h.apks)
	route("GET "+base+"apks/{apk}/versions", func(w http.ResponseWriter, r *http.Request) {
		h.apkVersions(w, r, strings.ReplaceAll(r.PathValue("apk"), "\x00", "?")) // "?" is in no apk name
	})

	route("GET /artifacts/api/store/summary", h.summary)
}

type handlers struct{ d *app.Deps }

// named serves a route whose path is .../{repo}/<kind>/<name>/<suffix>. The
// name is everything between: it may hold slashes, written "/" or "%2F".
// The Java pattern is greedy, so "x/tags/tags" names the image "x/tags".
// With suffix "" the handler gets the whole tail and splits it itself.
func (h *handlers) named(kind, suffix string, serve func(w http.ResponseWriter, r *http.Request, name string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// The path is /artifacts/api/repositories/<repo>/<kind>/<tail>.
		_, after, _ := strings.Cut(strings.TrimPrefix(r.URL.EscapedPath(), "/artifacts/api/repositories/"), "/")
		tail, ok := strings.CutPrefix(after, kind+"/")
		if !ok {
			http.NotFound(w, r)
			return
		}
		if suffix != "" {
			if tail, ok = strings.CutSuffix(tail, "/"+suffix); !ok {
				http.NotFound(w, r)
				return
			}
		}
		name, err := url.PathUnescape(tail)
		// No row holds a NUL byte, and the database refuses to be asked.
		if err != nil || name == "" || strings.ContainsRune(name, 0) {
			http.NotFound(w, r)
			return
		}
		serve(w, r, name)
	}
}

// imageLists is the catch-all below images/: the tail ends in /tags or in
// /manifests.
func (h *handlers) imageLists(w http.ResponseWriter, r *http.Request, tail string) {
	if image, ok := strings.CutSuffix(tail, "/tags"); ok && image != "" {
		h.tags(w, r, image)
	} else if image, ok := strings.CutSuffix(tail, "/manifests"); ok && image != "" {
		h.manifests(w, r, image)
	} else {
		http.NotFound(w, r)
	}
}

// repository checks that the repository of the request is there and has the
// type the route lists. It answers 404 or 400 itself and then returns false.
func (h *handlers) repository(w http.ResponseWriter, r *http.Request, want repositories.Type) (string, bool) {
	name := r.PathValue("repo")
	row, err := h.d.Queries().GetRepository(r.Context(), strings.ReplaceAll(name, "\x00", ""))
	switch {
	case err != nil && !isNoRows(err):
		// Never a 404: the repository would look gone while the database restarts.
		h.d.Fail(w, r, "reading repository "+name, err)
		return "", false
	case err != nil || row.Name != name:
		httpkit.Message(w, http.StatusNotFound, "No such artifacts repository: "+name)
		return "", false
	case row.Type != want.Key:
		is := repositories.Type{Key: row.Type}.Wire()
		httpkit.Message(w, http.StatusBadRequest, "Repository '"+name+"' is "+is+", not "+want.Wire())
		return "", false
	}
	return name, true
}

// instant is a time in the Java service's JSON form (Instant.toString).
type instant struct{ time.Time }

func (t instant) MarshalJSON() ([]byte, error) {
	return []byte(`"` + httpkit.Instant(t.Time) + `"`), nil
}

func (t *instant) UnmarshalJSON(raw []byte) error {
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return err
	}
	parsed, err := time.Parse(time.RFC3339Nano, text)
	t.Time = parsed
	return err
}

func at(t time.Time) instant { return instant{t} }

// optional is a time that may be null (accessedAt: never read).
func optional(t *time.Time) *instant {
	if t == nil {
		return nil
	}
	return &instant{*t}
}

// writeJSON answers 200 with v. Unlike encoding/json's default it does not
// escape <, > and &: the Java service does not.
func writeJSON(w http.ResponseWriter, v any) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	raw := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

func isNoRows(err error) bool { return errors.Is(err, pgx.ErrNoRows) }

// errAnswered: the helper has written the answer already.
var errAnswered = errors.New("explorer: answered")

// finish writes the answer of a list: the body, or the 500 of a failed read.
func (h *handlers) finish(w http.ResponseWriter, r *http.Request, what string, body any, err error) {
	switch {
	case errors.Is(err, errAnswered):
	case err != nil:
		h.d.Fail(w, r, what, err)
	default:
		writeJSON(w, body)
	}
}
