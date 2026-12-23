package explorer

import (
	"context"
	"path"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/apigen"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/docs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

// siteJSON is the Java DocsSiteSummary. SizeBytes is every file of every
// version of the site, the same bytes counted once.
type siteJSON = apigen.DocsSiteSummary

// docsVersionJSON is the Java DocsVersionSummary. SizeBytes counts the same
// bytes at two paths of the version once (the wire's totalBytes does not).
// Metadata is always there; its keys are sorted.
type docsVersionJSON = apigen.DocsVersionSummary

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

// ListDocsSiteSummaries is: the sites of a docs repository, by
// name. Cost: two reads of the repository's versions (docs.Versions) and
// one range scan per site for its size.
func (h *handlers) ListDocsSiteSummaries(ctx context.Context, call apigen.ListDocsSiteSummariesCall) (none apigen.ListDocsSiteSummariesAnswer, _ error) {
	repo, refused, err := h.repository(ctx, call.Repo(), repositories.Docs)
	switch {
	case err != nil:
		return none, err
	case refused != nil && refused.missing:
		return apigen.ListDocsSiteSummaries404(refused.why), nil
	case refused != nil:
		return apigen.ListDocsSiteSummaries400(refused.why), nil
	}
	list, err := h.listDocsSites(ctx, repo)
	if err != nil {
		return none, &app.Failure{What: "listing the docs sites of " + repo, Err: err}
	}
	return apigen.ListDocsSiteSummaries200(apigen.ListDocsSitesResponse{Sites: list}), nil
}

func (h *handlers) listDocsSites(ctx context.Context, repo string) ([]siteJSON, error) {
	versions, err := docs.Versions(ctx, h.d.DB, repo)
	if err != nil {
		return nil, err
	}
	catalog := docs.Catalog(versions)
	list := make([]siteJSON, 0, len(catalog))
	for _, s := range catalog {
		site := siteJSON{Name: s.Name, VersionCount: int64(s.VersionCount), LatestVersion: s.LatestVersion, LatestPublishedAt: at(s.LatestPublishedAt), SizeBytes: 0}
		// A name that is no directory name has no file.
		if dir, err := siteDir(repo, s.Name); err == nil {
			if site.SizeBytes, err = h.bytesUnder(ctx, repo, dir); err != nil {
				return nil, err
			}
		}
		list = append(list, site)
	}
	return list, nil
}

// ListDocsVersionSummaries is: the versions of one site, newest
// first. Cost: one read of the site's versions and one range scan per
// version for its size.
func (h *handlers) ListDocsVersionSummaries(ctx context.Context, call apigen.ListDocsVersionSummariesCall) (none apigen.ListDocsVersionSummariesAnswer, _ error) {
	site := call.Site()
	repo, refused, err := h.repository(ctx, call.Repo(), repositories.Docs)
	switch {
	case err != nil:
		return none, err
	case refused != nil && refused.missing:
		return apigen.ListDocsVersionSummaries404(refused.why), nil
	case refused != nil:
		return apigen.ListDocsVersionSummaries400(refused.why), nil
	}
	list, err := h.listDocsVersions(ctx, repo, site)
	if err != nil {
		return none, &app.Failure{What: "listing the versions of docs site " + site, Err: err}
	}
	return apigen.ListDocsVersionSummaries200(apigen.ListDocsVersionsResponse{Versions: list}), nil
}

func (h *handlers) listDocsVersions(ctx context.Context, repo, site string) ([]docsVersionJSON, error) {
	versions, err := docs.SiteVersions(ctx, h.d.DB, repo, site)
	if err != nil {
		return nil, err
	}
	list := make([]docsVersionJSON, 0, len(versions))
	for _, v := range versions {
		row := docsVersionJSON{Version: v.Version, FileCount: int32(v.FileCount), PublishedAt: at(v.PublishedAt), AccessedAt: optional(v.AccessedAt), Metadata: v.Meta, SizeBytes: 0}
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
	return list, nil
}
