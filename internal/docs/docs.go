// Package docs is the documentation bundles: /artifacts/docs/<repository>/...
// (java-surface.md, 15.1).
//
// # Routes
//
//	PUT        /artifacts/docs/<repo>/<site>/-/<version>          publish a .tar.gz, 201
//	GET        /artifacts/docs/<repo>/<site>/-/<version>          the version, with its file list
//	GET, HEAD  /artifacts/docs/<repo>/<site>/-/<version>/<path>   one file
//	GET        /artifacts/docs/<repo>/<site>                      the site's versions, newest first
//	GET        /artifacts/docs/<repo>                             the catalog of sites
//	DELETE     anything                                           405
//	anything else                                                 404
//
// Errors are one plain-text sentence without a newline. JSON answers are
// compact, with the Java service's key order.
//
// # On the volume
//
// A bundle is kept unpacked, because single files are what is served:
//
//	docs/<repo>/<site segments>/-/<version>/<file path>
//	docs/docs/@qits/ui-components/-/2026.1.0/index.html
//
// The uploaded .tar.gz is not kept. A publish unpacks into a temp directory
// on the volume and renames that directory into place inside the database
// transaction that writes the rows, so a half-unpacked site is never
// visible. Postgres holds docs_site (one row per version, with the publish
// metadata), docs_file (one row per file) and a stored_file row per file.
//
// # Two writers
//
// The docs_site row decides: the first writer of (repository, site, version)
// wins, the second waits for it and answers 409. Files of a version are
// never changed after the publish.
//
// # The Java service during the migration
//
// The Java service has no route for a whole bundle, so a version is copied
// in two steps. The first time anything asks for a version that is not
// here, its description and file list are copied (source 'upstream'; the
// publish time and metadata are the Java service's). The bytes of each file
// are copied the first time that file is read. CopyVersion copies the rest
// of a version in one go.
//
// What follows from that:
//   - A version that lives only in the Java service counts as published: a
//     PUT of it answers 409.
//   - The lists are the union. The versions of a site are the local ones
//     plus the Java service's. The catalog adds the Java service's counts to
//     the versions published here; it never counts a copied version twice.
//   - When the Java service cannot be asked, a list or a presence check
//     answers 502. It never answers 404 or a partial list: a client reads
//     404 as "publish now".
//   - An 'upstream' version may hold files with no bytes here yet. A GC that
//     deletes such a version only removes the copy; it comes back on the
//     next read while the Java service runs. Before the Java service is
//     switched off, run CopyVersion for every version to keep (Versions
//     shows StoredFiles against FileCount).
//
// # For the GC and the explorer
//
// Versions, SiteVersions, Catalog, Files, Delete, CopyVersion and Dir are the
// Go API; see api.go.
//
// # Differences from the Java service
//
//   - X-Artifacts-Meta-* keys are stored in lower case (httpkit.MetaHeaders).
//     Every key the platform's clients send is lower case already. A "meta."
//     query key is compared as it was sent.
//   - A file path must be a safe file name: no empty, "." or ".." segment
//     inside the path, no control character, no segment over 255 bytes, and
//     no path that is both a file and a directory. The Java service keeps
//     such paths as rows; here the publish answers 400.
//   - The cause after "the bundle is not a readable .tar.gz: " is Go's text.
package docs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/ingress"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
)

// Mount is the family's path prefix. The family routes everything below it
// itself, as the Java service does with its own route table: the catch-all
// 404 and the 405 for DELETE are this package's to answer.
const Mount = "/artifacts/docs"

// Family is this package's entry in internal/families.
func Family() app.Family { return app.Family{Name: "docs", Register: Register} }

// Register registers the mount. Reads need no role: the gate has already
// asked for a valid credential, or for a browser session on a file read.
func Register(mux app.Mux, d *app.Deps) {
	// Only a CI run publishes here. The guard refuses everyone else before
	// the route, in this family's body shape (Refuse).
	d.Guard.Claim(ingress.Surface{Prefix: Mount + "/", Methods: []string{http.MethodPut}, Refuse: Refuse})
	d.CountWith(repositories.Docs.Key, func(ctx context.Context, repository string) (int64, int64, error) {
		row, err := store.New(d.DB).DocsCount(ctx, repository)
		return row.Versions, row.DistinctBytes, err
	})
	h := &handler{d}
	mux.Handle(Mount, h)
	mux.Handle(Mount+"/", h)
}

// Refuse is the body of a refused publish on this surface: plain text, the
// sentence and a newline.
var Refuse ingress.Refusal = ingress.RefusePlain

type handler struct{ d *app.Deps }

// ServeHTTP is the route table. It matches the path as the client sent it,
// so an encoded slash in a site name is not a path separator.
func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.EscapedPath()
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		if g, ok := match(fileRE, path); ok {
			h.file(w, r, g[0], g[1], g[2], g[3])
			return
		}
		if r.Method == http.MethodHead {
			break // HEAD exists only on a file
		}
		if g, ok := match(bundleRE, path); ok {
			h.version(w, r, g[0], g[1], g[2])
			return
		}
		if g, ok := match(siteRE, path); ok {
			h.versions(w, r, g[0], g[1])
			return
		}
		if g, ok := match(sitesRE, path); ok {
			h.sites(w, r, g[0])
			return
		}
	case http.MethodPut:
		if g, ok := match(bundleRE, path); ok {
			h.publish(w, r, g[0], g[1], g[2])
			return
		}
	case http.MethodDelete:
		httpkit.Text(w, http.StatusMethodNotAllowed, "this docs repository does not implement delete")
		return
	}
	httpkit.Text(w, http.StatusNotFound, "not a route this docs repository serves: "+path)
}

// repository checks the repository row. It answers and returns false when
// the repository is not a docs repository.
func (h *handler) repository(w http.ResponseWriter, r *http.Request, name string) bool {
	_, err := repositories.Find(r.Context(), h.d.DB, name, repositories.Docs)
	switch {
	case err == nil:
		return true
	case errors.Is(err, repositories.ErrNotFound), errors.Is(err, repositories.ErrWrongType):
		httpkit.Text(w, http.StatusNotFound, "no such docs repository '"+name+"'; create it with PUT /artifacts/api/repositories/"+name+` {"type":"docs"}`)
	default:
		h.fail(w, "reading the repository", err)
	}
	return false
}

// fail logs err and answers the family's 500.
func (h *handler) fail(w http.ResponseWriter, what string, err error) {
	h.d.Log.Error("docs: "+what+" failed", "error", err)
	httpkit.Text(w, http.StatusInternalServerError, "internal docs repository error")
}

// upstreamFailure answers a failed call to the Java service in this
// family's shape. It is never a 404: the caller could not be told whether
// the thing exists.
func (h *handler) upstreamFailure(w http.ResponseWriter, what string, err error) {
	h.d.Log.Warn("docs: the Java service could not answer", "what", what, "error", err)
	var status *upstream.StatusError
	if errors.As(err, &status) && (status.Status == http.StatusUnauthorized || status.Status == http.StatusForbidden) {
		httpkit.Text(w, status.Status, "the Java artifact service refused this credential")
		return
	}
	httpkit.Text(w, http.StatusBadGateway, "the Java artifact service could not answer this request")
}

// caller is whose credential goes to the Java service. A browser session
// (a file read with the qits-session cookie) has no bearer; the gate has
// checked it, and the service asks with its own token.
func (h *handler) caller(r *http.Request) upstream.Caller {
	who := upstream.CallerOf(r)
	if who.Authorization == "" && h.d.Tokens != nil {
		if token, err := h.d.Tokens.Token(r.Context()); err == nil {
			who.Authorization = "Bearer " + token
		}
	}
	return who
}

// writeJSON answers as the Java wire routes do: compact, no escaping of
// < > &, "application/json; charset=utf-8" and an explicit length.
func writeJSON(w http.ResponseWriter, status int, v any) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		httpkit.Text(w, http.StatusInternalServerError, "internal docs repository error")
		return
	}
	body := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// description is a version as the wire shows it. Metadata is left out when
// empty; its keys are sorted. Files is only in the version document.
type description struct {
	Name        string            `json:"name"`
	Version     string            `json:"version"`
	FileCount   int               `json:"fileCount"`
	TotalBytes  int64             `json:"totalBytes"`
	PublishedAt string            `json:"publishedAt"`
	Metadata    map[string]string `json:"metadata,omitempty"`
	Files       *[]string         `json:"files,omitempty"`
}

func describe(v Version) description {
	return description{
		Name: v.Name, Version: v.Version, FileCount: v.FileCount, TotalBytes: v.TotalBytes,
		PublishedAt: httpkit.Instant(v.PublishedAt), Metadata: v.Meta,
	}
}

// predicates are the "meta.<key>=<value>" query parameters. When a key is
// sent twice the last value counts, as in the Java service.
func predicates(r *http.Request) map[string]string {
	out := map[string]string{}
	for key, values := range r.URL.Query() {
		if strings.HasPrefix(key, "meta.") && len(values) > 0 {
			out[strings.TrimPrefix(key, "meta.")] = values[len(values)-1]
		}
	}
	return out
}

func matches(meta, want map[string]string) bool {
	for k, v := range want {
		if got, ok := meta[k]; !ok || got != v {
			return false
		}
	}
	return true
}
