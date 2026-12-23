package docs

import (
	"errors"
	"net/http"
	"regexp"
	"strings"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

// The reading surface, /docs (qits-4628). It serves the bundles as web pages,
// for a browser and for the docs reader's frame:
//
//	GET, HEAD  /docs/<site>/-/<version>          302 to the same path with a slash
//	GET, HEAD  /docs/<site>/-/<version>/         index.html
//	GET, HEAD  /docs/<site>/-/<version>/<path>   one file
//	GET, HEAD  /docs/api/sites                   the catalog, grouped by scope
//	GET, HEAD  /docs/api/versions?site=[&branch=]
//	GET, HEAD  /docs/api/version?site=&version=
//	any other method                             405
//	anything else                                404
//
// It has a mount of its own, because on /artifacts/docs the version path
// without a slash is the version document that the store's clients read, so it
// cannot redirect. A bundle names its files relative to its directory: without
// the slash every one of them would be 404.
//
// Every error is plain text, never HTML: a browser would show an HTML error in
// place of the page.

// PagesMount is the path prefix of the reading surface.
const PagesMount = "/docs"

// pagesRepository is the docs repository the reading surface shows. Its URLs
// name no repository.
const pagesRepository = "docs"

// indexFile is what a version root serves.
const indexFile = "index.html"

// metaBranch is the metadata key ?branch= filters on.
const metaBranch = "git.branch.name"

const (
	cacheNever      = "no-store"
	cacheRevalidate = "public, max-age=0, must-revalidate"
)

var (
	pageRootRE = regexp.MustCompile(`^` + PagesMount + `/(` + reName + `)/-/(` + reVersion + `)$`)
	pageFileRE = regexp.MustCompile(`^` + PagesMount + `/(` + reName + `)/-/(` + reVersion + `)/(.*)$`)
	nameRE     = regexp.MustCompile(`^` + reName + `$`)
	versionRE  = regexp.MustCompile(`^` + reVersion + `$`)
)

// reserved says whether a site name starts with the reading surface's own
// "api/", or with "q/". Such a site can be published, but not read as a page.
func reserved(name string) bool {
	return strings.HasPrefix(name, "api/") || strings.HasPrefix(name, "q/")
}

type pages struct{ *handler }

// ServeHTTP is the route table of the reading surface.
func (p pages) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		refusePage(w, http.StatusMethodNotAllowed, "the docs pages are read only")
		return
	}
	path := r.URL.EscapedPath()
	switch path {
	case PagesMount + "/api/sites":
		p.scopes(w, r)
		return
	case PagesMount + "/api/versions":
		p.siteVersions(w, r)
		return
	case PagesMount + "/api/version":
		p.document(w, r)
		return
	}
	if g, ok := match(pageRootRE, path); ok && !reserved(g[0]) {
		// Not cached. Whether the version exists is the next request's answer.
		w.Header().Set("Cache-Control", cacheNever)
		w.Header().Set("Location", path+"/")
		w.WriteHeader(http.StatusFound)
		return
	}
	if g, ok := match(pageFileRE, path); ok && !reserved(g[0]) {
		file := g[2]
		if file == "" {
			file = indexFile
		}
		p.page(w, r, g[0], g[1], file)
		return
	}
	refusePage(w, http.StatusNotFound, "not a docs page: "+path)
}

// page sends one file. An index.html is asked for again each time; the names
// of the files it uses carry a content hash, so those are kept.
func (p pages) page(w http.ResponseWriter, r *http.Request, name, version, path string) {
	f, err := p.open(r.Context(), pagesRepository, name, version, path)
	switch {
	case errors.Is(err, errAbsent), errors.Is(err, errUnstored):
		refusePage(w, http.StatusNotFound, "no such file in "+name+"@"+version+": "+path)
	case err != nil:
		p.failPage(w, r, "reading a file", err)
	default:
		cache := cacheForever
		if path == indexFile || strings.HasSuffix(path, "/"+indexFile) {
			cache = cacheRevalidate
		}
		p.send(w, r, f, cache)
	}
}

// scopes is the catalog: the sites in name order, grouped by the "@scope" of
// their name. Sites without a scope are in the group "".
func (p pages) scopes(w http.ResponseWriter, r *http.Request) {
	all, err := store.New(p.d.DB).DocsListAllVersions(r.Context(), pagesRepository)
	if err != nil {
		p.failPage(w, r, "listing sites", err)
		return
	}
	versions := make([]Version, 0, len(all))
	for _, row := range all {
		versions = append(versions, versionOf(row))
	}
	type doc struct {
		Name          string `json:"name"`
		ShortName     string `json:"shortName"`
		VersionCount  int    `json:"versionCount"`
		LatestVersion string `json:"latestVersion"`
	}
	type group struct {
		Scope string `json:"scope"`
		Docs  []doc  `json:"docs"`
	}
	groups, at := []group{}, map[string]int{}
	for _, s := range Catalog(versions) {
		scope, short := "", s.Name
		if before, after, ok := strings.Cut(s.Name, "/"); ok && strings.HasPrefix(before, "@") {
			scope, short = before, after
		}
		i, ok := at[scope]
		if !ok {
			i = len(groups)
			at[scope] = i
			groups = append(groups, group{Scope: scope})
		}
		groups[i].Docs = append(groups[i].Docs, doc{s.Name, short, s.VersionCount, s.LatestVersion})
	}
	answerPage(w, struct {
		Scopes []group `json:"scopes"`
	}{groups})
}

// siteVersions lists one site's versions, newest first. A known site with no
// version of the branch is an empty list, not a 404.
func (p pages) siteVersions(w http.ResponseWriter, r *http.Request) {
	name, branch := r.URL.Query().Get("site"), r.URL.Query().Get("branch")
	if blank(name) {
		refusePage(w, http.StatusBadRequest, "?site= is required")
		return
	}
	var all []Version
	if nameRE.MatchString(name) {
		var err error
		if all, err = SiteVersions(r.Context(), p.d.DB, pagesRepository, name); err != nil {
			p.failPage(w, r, "listing versions", err)
			return
		}
	}
	if len(all) == 0 {
		refusePage(w, http.StatusNotFound, "nothing is published under '"+name+"'")
		return
	}
	type line struct {
		Version     string            `json:"version"`
		FileCount   int               `json:"fileCount"`
		TotalBytes  int64             `json:"totalBytes"`
		PublishedAt string            `json:"publishedAt"`
		Metadata    map[string]string `json:"metadata,omitempty"`
	}
	listed := []line{}
	for _, v := range all {
		if blank(branch) || matches(v.Meta, map[string]string{metaBranch: branch}) {
			listed = append(listed, line{v.Version, v.FileCount, v.TotalBytes, httpkit.Instant(v.PublishedAt), v.Meta})
		}
	}
	answerPage(w, struct {
		Name     string `json:"name"`
		Versions []line `json:"versions"`
	}{name, listed})
}

// document is one version with its file list: the document of /artifacts/docs.
func (p pages) document(w http.ResponseWriter, r *http.Request) {
	name, version := r.URL.Query().Get("site"), r.URL.Query().Get("version")
	if blank(name) || blank(version) {
		refusePage(w, http.StatusBadRequest, "?site= and ?version= are both required")
		return
	}
	out, found := description{}, false
	if nameRE.MatchString(name) && versionRE.MatchString(version) {
		var err error
		if out, found, err = p.detail(r.Context(), pagesRepository, name, version); err != nil {
			p.failPage(w, r, "reading a version", err)
			return
		}
	}
	if !found {
		refusePage(w, http.StatusNotFound, "no such version: "+name+"@"+version)
		return
	}
	answerPage(w, out)
}

func blank(s string) bool { return strings.TrimSpace(s) == "" }

// answerPage answers JSON that no cache may keep: a publish changes it.
func answerPage(w http.ResponseWriter, v any) {
	w.Header().Set("Cache-Control", cacheNever)
	writeJSON(w, http.StatusOK, v)
}

func refusePage(w http.ResponseWriter, status int, text string) {
	w.Header().Set("Cache-Control", cacheNever)
	httpkit.Text(w, status, text)
}

// failPage logs err and answers 500, so that a broken store is never a 404.
func (p pages) failPage(w http.ResponseWriter, r *http.Request, what string, err error) {
	p.d.LogFailure(r, "docs: "+what+" for a page failed", err)
	refusePage(w, http.StatusInternalServerError, "internal docs error")
}
