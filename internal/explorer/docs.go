package explorer

import (
	"context"
	"net/http"
	"path"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/docs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

// siteJSON is the Java DocsSiteSummary. SizeBytes is every file of every
// version of the site, the same bytes counted once.
type siteJSON struct {
	Name              string  `json:"name"`
	VersionCount      int64   `json:"versionCount"`
	LatestVersion     string  `json:"latestVersion"`
	LatestPublishedAt instant `json:"latestPublishedAt"`
	SizeBytes         int64   `json:"sizeBytes"`
}

// docsVersionJSON is the Java DocsVersionSummary. SizeBytes counts the same
// bytes at two paths of the version once (the wire's totalBytes does not).
// Metadata is always there; its keys are sorted.
type docsVersionJSON struct {
	Version     string            `json:"version"`
	FileCount   int               `json:"fileCount"`
	SizeBytes   int64             `json:"sizeBytes"`
	PublishedAt instant           `json:"publishedAt"`
	AccessedAt  *instant          `json:"accessedAt"`
	Metadata    map[string]string `json:"metadata"`
}

// bytesUnder is the bytes of the stored files below dir, the same bytes
// counted once. It reads the stored_file rows: one index range scan.
func (h *handlers) bytesUnder(ctx context.Context, repo, dir string) (int64, error) {
	return h.d.Queries().ExplorerDistinctBytesUnder(ctx, store.ExplorerDistinctBytesUnderParams{Repository: repo, Prefix: files.Prefix(dir)})
}

// siteDir is the directory that holds every version of a site: the parent
// of a version's directory (docs.Dir).
func siteDir(repo, name string) (string, error) {
	dir, err := docs.Dir(repo, name, "v")
	return path.Dir(dir), err
}

// docsSites is listDocsSiteSummaries: the sites of a docs repository, by
// name. Cost: two reads of the repository's versions (docs.Versions) and
// one range scan per site for its size.
func (h *handlers) docsSites(w http.ResponseWriter, r *http.Request) {
	repo, ok := h.repository(w, r, repositories.Docs)
	if !ok {
		return
	}
	list, err := h.listDocsSites(w, r, repo)
	h.finish(w, "listing the docs sites of "+repo, map[string]any{"sites": list}, err)
}

func (h *handlers) listDocsSites(w http.ResponseWriter, r *http.Request, repo string) ([]siteJSON, error) {
	ctx := r.Context()
	versions, err := docs.Versions(ctx, h.d.DB, repo)
	if err != nil {
		return nil, err
	}
	catalog := docs.Catalog(versions)
	list := make([]siteJSON, 0, len(catalog))
	for _, s := range catalog {
		site := siteJSON{Name: s.Name, VersionCount: int64(s.VersionCount), LatestVersion: s.LatestVersion, LatestPublishedAt: at(s.LatestPublishedAt)}
		// A name that is no directory name has no file.
		if dir, err := siteDir(repo, s.Name); err == nil {
			if site.SizeBytes, err = h.bytesUnder(ctx, repo, dir); err != nil {
				return nil, err
			}
		}
		list = append(list, site)
	}
	if h.d.Upstream.Enabled() { // upstream
		return h.unionDocsSites(w, r, versions, list)
	}
	return list, nil
}

// docsVersions is listDocsVersionSummaries: the versions of one site, newest
// first. Cost: one read of the site's versions and one range scan per
// version for its size.
func (h *handlers) docsVersions(w http.ResponseWriter, r *http.Request, site string) {
	repo, ok := h.repository(w, r, repositories.Docs)
	if !ok {
		return
	}
	list, err := h.listDocsVersions(w, r, repo, site)
	h.finish(w, "listing the versions of docs site "+site, map[string]any{"versions": list}, err)
}

func (h *handlers) listDocsVersions(w http.ResponseWriter, r *http.Request, repo, site string) ([]docsVersionJSON, error) {
	ctx := r.Context()
	versions, err := docs.SiteVersions(ctx, h.d.DB, repo, site)
	if err != nil {
		return nil, err
	}
	list := make([]docsVersionJSON, 0, len(versions))
	for _, v := range versions {
		row := docsVersionJSON{Version: v.Version, FileCount: v.FileCount, PublishedAt: at(v.PublishedAt), AccessedAt: optional(v.AccessedAt), Metadata: v.Meta}
		if row.Metadata == nil {
			row.Metadata = map[string]string{}
		}
		if dir, err := docs.Dir(repo, site, v.Version); err == nil {
			if row.SizeBytes, err = h.bytesUnder(ctx, repo, dir); err != nil {
				return nil, err
			}
		}
		list = append(list, row)
	}
	if h.d.Upstream.Enabled() { // upstream
		return h.unionDocsVersions(w, r, versions, list)
	}
	return list, nil
}
