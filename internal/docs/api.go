package docs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
)

// The Go API of the docs family, for the GC and the explorer. It reads and
// deletes what is in this store only; it never asks the Java service
// (Copy and CopyVersion are the exceptions, and say so).

// MetaRepository is the metadata key that names the source repository of a
// version. The catalog shows it as latestRepository.
const MetaRepository = "git.repository.name"

// Version is one published version of a site.
type Version struct {
	Repository, Name, Version string
	// FileCount and TotalBytes are the figures of the publish: every file,
	// and the plain sum of the file sizes.
	FileCount  int
	TotalBytes int64
	// PublishedAt is the publish time (the Java service's for a copy).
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
	// published version, fewer for a copy that was not read whole.
	// StoredBytes are the bytes of the distinct files here (the same bytes
	// at two paths count once). Both are set by Versions and SiteVersions
	// only when asked for (WithStored).
	StoredFiles int
	StoredBytes int64
}

// File is one file of a version.
type File struct {
	Path, MediaType string
	// Stored is false while the bytes are still only in the Java service.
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
	return out, nil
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
	return out, nil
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

// errFileGone: the version was deleted while one of its files was copied.
var errFileGone = errors.New("docs: the version is gone")

// storeCopied files one file's bytes that came from the Java service: the
// stored_file row, the file, and the docs_file row that now knows them.
func storeCopied(ctx context.Context, d *app.Deps, temp *blobfs.Temp, repository, name, version, path, mediaType string) error {
	dir, err := Dir(repository, name, version)
	if err != nil {
		temp.Discard()
		return err
	}
	target, err := blobfs.JoinPath(dir, path)
	if err != nil {
		temp.Discard()
		return err
	}
	if mediaType == "" {
		mediaType = mediaTypeOf(path)
	}
	mark := func(size int64, sha string) func(q *store.Queries) error {
		return func(q *store.Queries) error {
			n, err := q.DocsMarkFileStored(ctx, store.DocsMarkFileStoredParams{
				Repository: repository, Name: name, Version: version, Path: path,
				SizeBytes: &size, Sha256: &sha, MediaType: mediaType,
			})
			if err == nil && n == 0 {
				return errFileGone // undoes the stored_file row too
			}
			return err
		}
	}
	outcome, row, err := d.Files.Publish(ctx, temp, files.New{
		Path: target, Repository: repository, ContentType: mediaType, Source: files.SourceUpstream,
	}, mark(temp.Size(), temp.SHA256()))
	if err != nil || outcome == files.Created {
		return err
	}
	// The file was here already (two readers copied it at once, or an
	// earlier copy stopped half way): make the family's row agree with it.
	return mark(row.SizeBytes, row.Sha256)(d.Queries())
}

// CopyVersion copies from the Java service every file of a version whose
// bytes are not here yet, and returns how many it copied. The version must
// be known here (anything that asked for it has copied its description);
// Copy also takes a version that is not. who needs a credential the Java
// service takes.
func CopyVersion(ctx context.Context, d *app.Deps, who upstream.Caller, repository, name, version string) (int, error) {
	copied, _, err := copyFiles(ctx, d, who, repository, name, version)
	return copied, err
}

// Copy copies one version from the Java service into this store: its
// description with the publish time the Java service recorded, its file
// list, and the bytes of every file that is not here yet. It is for the
// backfill; a read copies the same things one file at a time.
//
// copied is false and bytes is 0 when the whole version is stored here
// already. bytes is what this call fetched from the Java service (file
// bytes). The Java service does not have the version, or one of its listed
// files: an error that wraps upstream.ErrNotFound. Upstream off:
// upstream.ErrOff. A call that fails half way keeps the files it copied;
// the next call copies the rest.
func Copy(ctx context.Context, d *app.Deps, who upstream.Caller, repository, name, version string) (copied bool, bytes int64, err error) {
	site, found, err := getSite(ctx, d.DB, repository, name, version)
	if err != nil {
		return false, 0, err
	}
	if !found {
		if site, err = adoptFromJava(ctx, d, who, repository, name, version); err != nil {
			if errors.Is(err, upstream.ErrNotFound) {
				err = fmt.Errorf("docs: %s@%s: %w", name, version, err)
			}
			return false, 0, err
		}
	}
	if site.Source != files.SourceUpstream {
		return false, 0, nil // published here: every file came with the publish
	}
	n, bytes, err := copyFiles(ctx, d, who, repository, name, version)
	return n > 0 || !found, bytes, err
}

// copyFiles fetches every file of a version whose bytes are not here. It
// returns how many files it copied and their bytes.
func copyFiles(ctx context.Context, d *app.Deps, who upstream.Caller, repository, name, version string) (copied int, bytes int64, err error) {
	list, err := Files(ctx, d.DB, repository, name, version)
	if err != nil {
		return 0, 0, err
	}
	for _, f := range list {
		if f.Stored {
			continue
		}
		got, err := d.Upstream.Fetch(ctx, who, wireFilePath(repository, name, version, f.Path), blobfs.WriteOptions{MaxBytes: d.Config.Limits.Docs})
		if err != nil {
			if errors.Is(err, upstream.ErrNotFound) {
				err = fmt.Errorf("docs: %s@%s: file %s: %w", name, version, f.Path, err)
			}
			return copied, bytes, err
		}
		size := got.Temp.Size()
		if err := storeCopied(ctx, d, got.Temp, repository, name, version, f.Path, got.Header.Get("Content-Type")); err != nil {
			return copied, bytes + size, err
		}
		copied++
		bytes += size
	}
	return copied, bytes, nil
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
