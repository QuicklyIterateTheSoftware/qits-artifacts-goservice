package docs

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
)

// Everything in this file exists for the migration from the Java service.
// To remove the migration: delete this file, Copy, CopyVersion and storeCopied,
// and the calls marked "upstream" in read.go and publish.go.

// javaDocBytes caps a JSON document of the Java service. A version document
// lists up to 20000 paths.
const javaDocBytes = 64 << 20

// javaVersion is a version as the Java service describes it.
type javaVersion struct {
	Name        string            `json:"name"`
	Version     string            `json:"version"`
	FileCount   int               `json:"fileCount"`
	TotalBytes  int64             `json:"totalBytes"`
	PublishedAt time.Time         `json:"publishedAt"`
	Metadata    map[string]string `json:"metadata"`
	Files       []string          `json:"files"`
}

func (j javaVersion) version(repository string) Version {
	meta := j.Metadata
	if len(meta) == 0 {
		meta = nil
	}
	return Version{
		Repository: repository, Name: j.Name, Version: j.Version, FileCount: j.FileCount, TotalBytes: j.TotalBytes,
		PublishedAt: j.PublishedAt, Source: files.SourceUpstream, Meta: meta,
	}
}

// find returns a version: the local row, or, when it is not here and the
// Java service has it, a copy of its description and file list (the bytes
// follow file by file, on a read). found is false when it is in neither
// place. An error means the Java service could not be asked: the caller
// must not treat the version as absent.
func (h *handler) find(ctx context.Context, who upstream.Caller, repository, name, version string) (Version, bool, error) {
	v, found, err := getSite(ctx, h.d.DB, repository, name, version)
	if err != nil || found || !h.d.Upstream.Enabled() {
		return v, found, err
	}
	v, err = adoptFromJava(ctx, h.d, who, repository, name, version)
	if errors.Is(err, upstream.ErrNotFound) || errors.Is(err, upstream.ErrOff) {
		return Version{}, false, nil
	}
	return v, err == nil, err
}

// adoptFromJava reads the description of a version that is not here from
// the Java service and writes its rows. The errors are the upstream's:
// ErrOff, ErrNotFound when the Java service does not have the version.
func adoptFromJava(ctx context.Context, d *app.Deps, who upstream.Caller, repository, name, version string) (Version, error) {
	var doc javaVersion
	if err := d.Upstream.GetJSON(ctx, who, wirePath(repository, name, version), javaDocBytes, &doc); err != nil {
		return Version{}, err
	}
	v, found, err := adopt(ctx, d, repository, name, version, doc)
	if err == nil && !found {
		err = errFileGone // deleted between the insert and the read
	}
	return v, err
}

// adopt writes the rows of a version that the Java service described. Two
// processes may adopt the same version at once: the first row wins and both
// answer from it.
func adopt(ctx context.Context, d *app.Deps, repository, name, version string, doc javaVersion) (Version, bool, error) {
	meta := []byte("{}")
	if len(doc.Metadata) > 0 {
		var err error
		if meta, err = json.Marshal(doc.Metadata); err != nil {
			return Version{}, false, err
		}
	}
	types := make([]string, len(doc.Files))
	for i, path := range doc.Files {
		types[i] = mediaTypeOf(path)
	}
	tx, err := d.DB.Begin(ctx)
	if err != nil {
		return Version{}, false, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	q := store.New(tx)
	row, err := q.DocsInsertSite(ctx, store.DocsInsertSiteParams{
		Repository: repository, Name: name, Version: version,
		FileCount: int32(doc.FileCount), TotalBytes: doc.TotalBytes,
		PublishedAt: pgtype.Timestamptz{Time: doc.PublishedAt, Valid: true},
		Source:      files.SourceUpstream, Meta: meta, StoredAt: stamp(d.Clock()),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		// Another request made the row while this one asked the Java service.
		_ = tx.Rollback(ctx)
		return getSite(ctx, d.DB, repository, name, version)
	}
	if err != nil {
		return Version{}, false, err
	}
	if err := q.DocsInsertUnstoredFiles(ctx, store.DocsInsertUnstoredFilesParams{
		Repository: repository, Name: name, Version: version, Paths: doc.Files, MediaTypes: types,
	}); err != nil {
		return Version{}, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Version{}, false, err
	}
	return versionOf(row), true, nil
}

// stamp is a time as the database keeps it: UTC, whole microseconds.
func stamp(t time.Time) pgtype.Timestamptz {
	return pgtype.Timestamptz{Time: t.UTC().Truncate(time.Microsecond), Valid: true}
}

// javaVersions asks the Java service for the versions of a site, with the
// request's own query (its meta. filters). known is false when the Java
// service has no such site.
func (h *handler) javaVersions(ctx context.Context, who upstream.Caller, requestPath, repository string) (versions []Version, known bool, err error) {
	var doc struct {
		Versions []javaVersion `json:"versions"`
	}
	err = h.d.Upstream.GetJSON(ctx, who, requestPath, javaDocBytes, &doc)
	if errors.Is(err, upstream.ErrNotFound) || errors.Is(err, upstream.ErrOff) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	for _, v := range doc.Versions {
		versions = append(versions, v.version(repository))
	}
	return versions, true, nil
}

// javaCatalog asks the Java service for its catalog of sites.
func (h *handler) javaCatalog(ctx context.Context, who upstream.Caller, requestPath string) ([]Site, error) {
	var doc struct {
		Sites []struct {
			Name              string    `json:"name"`
			VersionCount      int       `json:"versionCount"`
			LatestVersion     string    `json:"latestVersion"`
			LatestPublishedAt time.Time `json:"latestPublishedAt"`
			LatestRepository  *string   `json:"latestRepository"`
		} `json:"sites"`
	}
	err := h.d.Upstream.GetJSON(ctx, who, requestPath, javaDocBytes, &doc)
	if errors.Is(err, upstream.ErrNotFound) || errors.Is(err, upstream.ErrOff) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := make([]Site, 0, len(doc.Sites))
	for _, s := range doc.Sites {
		out = append(out, Site{s.Name, s.VersionCount, s.LatestVersion, s.LatestPublishedAt, s.LatestRepository})
	}
	return out, nil
}

// mergeVersions joins the local versions of a site with the Java service's:
// a version that is in both is shown once, from the local row. Newest first.
func mergeVersions(local, java []Version) []Version {
	have := map[string]bool{}
	out := make([]Version, 0, len(local)+len(java))
	for _, v := range local {
		have[v.Version] = true
		out = append(out, v)
	}
	for _, v := range java {
		if !have[v.Version] {
			out = append(out, v)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].PublishedAt.Equal(out[j].PublishedAt) {
			return out[i].PublishedAt.After(out[j].PublishedAt)
		}
		return out[i].Version > out[j].Version
	})
	return out
}

// mergeCatalog adds the Java service's catalog to the catalog of the
// versions published here. published must hold only versions of source
// 'publish': a copied version is already in the Java service's count.
func mergeCatalog(published, java []Site) []Site {
	byName := map[string]Site{}
	for _, s := range java {
		byName[s.Name] = s
	}
	for _, s := range published {
		j, both := byName[s.Name]
		if !both {
			byName[s.Name] = s
			continue
		}
		s.VersionCount += j.VersionCount
		if j.LatestPublishedAt.After(s.LatestPublishedAt) {
			s.LatestVersion, s.LatestPublishedAt, s.LatestRepository = j.LatestVersion, j.LatestPublishedAt, j.LatestRepository
		}
		byName[s.Name] = s
	}
	out := make([]Site, 0, len(byName))
	for _, s := range byName {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
