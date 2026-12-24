package docs

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/releaseorigin"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

// The Go API of the docs family, for the GC and the explorer. It reads and
// deletes what is in this store.

// MetaRepository is the metadata key that names the source repository of a
// version. The catalog shows it as latestRepository. The reads give the
// repository's present name (followRenames), the table keeps what was sent.
const MetaRepository = "git.repository.name"

// MetaProject is the metadata key that names the project of that repository,
// by its slug. A version published before its publisher sent it has none.
const MetaProject = "qits.project.slug"

// Version is one published version of a site.
type Version struct {
	Repository, Name, Version string
	// FileCount and TotalBytes are the figures of the publish: every file,
	// and the plain sum of the file sizes.
	FileCount  int
	TotalBytes int64
	// PublishedAt is the publish time (the Java service's for a version
	// copied from it before it was retired).
	PublishedAt time.Time
	// AccessedAt is the last read of one of its files; nil: never read.
	AccessedAt *time.Time
	// StoredAt is when the version arrived in this store.
	StoredAt time.Time
	// Source is files.SourcePublish or files.SourceUpstream.
	Source      string
	PublishedBy string
	Meta        map[string]string
	// StoredFiles is how many files have their bytes here: FileCount for a
	// published version, possibly fewer for a version copied from the
	// retired Java service.
	// StoredBytes are the bytes of the distinct files here (the same bytes
	// at two paths count once). Both are set by Versions and SiteVersions
	// only when asked for (WithStored).
	StoredFiles int
	StoredBytes int64
}

// File is one file of a version.
type File struct {
	Path, MediaType string
	// Stored is false for a file of a version copied from the retired Java
	// service whose bytes never arrived. A read of it answers 404.
	Stored bool
	Size   int64
	SHA256 string
}

func versionOf(row store.DocsSite) Version {
	v := Version{
		Repository: row.Repository, Name: row.Name, Version: row.Version,
		FileCount: int(row.FileCount), TotalBytes: row.TotalBytes,
		PublishedAt: row.PublishedAt.Time, StoredAt: row.StoredAt.Time, Source: row.Source,
	}
	if row.AccessedAt.Valid {
		t := row.AccessedAt.Time
		v.AccessedAt = &t
	}
	if row.PublishedBy != nil {
		v.PublishedBy = *row.PublishedBy
	}
	if len(row.Meta) > 0 {
		_ = json.Unmarshal(row.Meta, &v.Meta)
	}
	if len(v.Meta) == 0 {
		v.Meta = nil
	}
	return v
}

// Versions returns every version of a repository: by site name (byte order),
// newest first within a site. StoredFiles and StoredBytes are set.
func Versions(ctx context.Context, db store.DBTX, repository string) ([]Version, error) {
	q := store.New(db)
	rows, err := q.DocsListAllVersions(ctx, repository)
	if err != nil {
		return nil, err
	}
	totals, err := q.DocsStoredTotals(ctx, repository)
	if err != nil {
		return nil, err
	}
	type key struct{ name, version string }
	stored := make(map[key]store.DocsStoredTotalsRow, len(totals))
	for _, t := range totals {
		stored[key{t.Name, t.Version}] = t
	}
	out := make([]Version, 0, len(rows))
	for _, row := range rows {
		v := versionOf(row)
		t := stored[key{row.Name, row.Version}]
		v.StoredFiles, v.StoredBytes = int(t.StoredFiles), t.DistinctBytes
		out = append(out, v)
	}
	return out, followRenames(ctx, db, "", out)
}

// SiteVersions returns the versions of one site, newest first. StoredFiles
// and StoredBytes are not set.
func SiteVersions(ctx context.Context, db store.DBTX, repository, name string) ([]Version, error) {
	rows, err := store.New(db).DocsListSiteVersions(ctx, store.DocsListSiteVersionsParams{Repository: repository, Name: name})
	if err != nil {
		return nil, err
	}
	out := make([]Version, 0, len(rows))
	for _, row := range rows {
		out = append(out, versionOf(row))
	}
	return out, followRenames(ctx, db, name, out)
}

// followRenames gives the versions of a renamed repository its present name in
// MetaRepository (qits-5162). The metadata has no id, and another repository may
// have the name by now, so the release of the same version says whose it is: it
// must name the same repository, and the same project where both name one. A
// version without such a release keeps the name it was published with. name is
// the site of all the versions, or "" when they are of several.
func followRenames(ctx context.Context, db store.DBTX, name string, versions []Version) error {
	renamed, err := releaseorigin.RenamedVersions(ctx, db, "docs", name)
	if err != nil {
		return err
	}
	for _, v := range versions {
		r, ok := renamed[releaseorigin.Version{Package: v.Name, Version: v.Version}]
		if !ok || v.Meta[MetaRepository] != r.Recorded {
			continue
		}
		if project := v.Meta[MetaProject]; project != "" && r.Project != "" && project != r.Project {
			continue
		}
		v.Meta[MetaRepository] = r.Present
	}
	return nil
}

// Site is one line of the catalog.
type Site struct {
	Name              string
	VersionCount      int
	LatestVersion     string
	LatestPublishedAt time.Time
	// LatestRepository is the newest version's MetaRepository value; nil
	// when that version has none.
	LatestRepository *string
}

// Catalog folds versions into one line per site, by name (byte order). The
// newest version of a site is the one with the latest publish time.
func Catalog(versions []Version) []Site {
	byName := map[string]*Site{}
	for _, v := range versions {
		s := byName[v.Name]
		if s == nil {
			s = &Site{Name: v.Name}
			byName[v.Name] = s
		}
		s.VersionCount++
		if s.LatestVersion == "" || v.PublishedAt.After(s.LatestPublishedAt) {
			s.LatestVersion, s.LatestPublishedAt, s.LatestRepository = v.Version, v.PublishedAt, nil
			if repo, ok := v.Meta[MetaRepository]; ok {
				s.LatestRepository = &repo
			}
		}
	}
	out := make([]Site, 0, len(byName))
	for _, s := range byName {
		out = append(out, *s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Files returns the files of one version, in path order (byte order).
func Files(ctx context.Context, db store.DBTX, repository, name, version string) ([]File, error) {
	rows, err := store.New(db).DocsListFiles(ctx, store.DocsListFilesParams{Repository: repository, Name: name, Version: version})
	if err != nil {
		return nil, err
	}
	out := make([]File, 0, len(rows))
	for _, row := range rows {
		out = append(out, fileOf(row.Path, row.MediaType, row.SizeBytes, row.Sha256))
	}
	return out, nil
}

func fileOf(path, mediaType string, size *int64, sha *string) File {
	f := File{Path: path, MediaType: mediaType}
	if size != nil && sha != nil {
		f.Stored, f.Size, f.SHA256 = true, *size, *sha
	}
	return f
}

// Delete removes one version: its rows (docs_site, docs_file and the
// stored_file rows of its files) in one transaction, then its directory. It
// reports whether the version was there. There is no way to delete one file
// of a version, and no tombstone: the version may be published again.
func Delete(ctx context.Context, d *app.Deps, repository, name, version string) (bool, error) {
	dir, err := Dir(repository, name, version)
	if err != nil {
		return false, err
	}
	tx, err := d.DB.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	q := store.New(tx)
	n, err := q.DocsDeleteSite(ctx, store.DocsDeleteSiteParams{Repository: repository, Name: name, Version: version})
	if err != nil {
		return false, err
	}
	if _, err := q.DocsDeleteStoredFiles(ctx, store.DocsDeleteStoredFilesParams{Repository: repository, Prefix: files.Prefix(dir)}); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	// The rows are gone, so nothing serves these files any more.
	return n > 0, d.Volume.DeleteTree(dir)
}

// getSite reads one version's row. found is false when it is not here.
func getSite(ctx context.Context, db store.DBTX, repository, name, version string) (Version, bool, error) {
	row, err := store.New(db).DocsGetSite(ctx, store.DocsGetSiteParams{Repository: repository, Name: name, Version: version})
	if errors.Is(err, pgx.ErrNoRows) {
		return Version{}, false, nil
	}
	if err != nil {
		return Version{}, false, err
	}
	return versionOf(row), true, nil
}

// VolumeFile is one file of a version whose bytes are here, as the GC reads
// it: its stored_file row.
type VolumeFile struct {
	// Path is the path on the volume, the key of the stored_file row.
	Path   string
	SHA256 string
	Size   int64
	// StoredAt is when the bytes arrived on this volume (the GC grace window).
	StoredAt time.Time
}

// VolumeFiles returns the files of one version that have their bytes here,
// in path order. A file of a copied version that nobody has read yet is not
// in the list.
func VolumeFiles(ctx context.Context, db store.DBTX, repository, name, version string) ([]VolumeFile, error) {
	dir, err := Dir(repository, name, version)
	if err != nil {
		return nil, err
	}
	rows, err := store.New(db).ListStoredFilesUnder(ctx, store.ListStoredFilesUnderParams{Repository: repository, Prefix: files.Prefix(dir)})
	if err != nil {
		return nil, err
	}
	out := make([]VolumeFile, 0, len(rows))
	for _, r := range rows {
		out = append(out, VolumeFile{Path: r.Path, SHA256: r.Sha256, Size: r.SizeBytes, StoredAt: r.StoredAt.Time})
	}
	return out, nil
}
