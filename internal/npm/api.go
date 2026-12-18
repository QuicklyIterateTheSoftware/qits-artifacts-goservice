package npm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/contenthash"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

// The Go API of the npm store, for the families that read or clean it: the
// explorer (lists), the GC and the purge (candidates, keep closure, Delete)
// and the content-hash reads.

// Package is one package of a repository.
type Package struct {
	Name         string
	VersionCount int64
	// Latest is the version the latest dist-tag names, or nil.
	Latest *string
}

// Version is one published version.
type Version struct {
	Repository string
	Package    string
	Version    string
	// TarballPath is the tarball's path on the volume and the key of its
	// stored_file row.
	TarballPath string
	SizeBytes   int64
	SHA256      string
	Integrity   string // sha512-<base64>
	Shasum      string // SHA-1, hex
	// PublishedAt is when the version row was written (the explorer's
	// publishedAt). For a version copied from the retired Java service it
	// is the time of the copy.
	PublishedAt time.Time
	// StoredAt is when the bytes arrived (the GC's grace window).
	StoredAt time.Time
	// AccessedAt is the last tarball GET or HEAD, written at most once an
	// hour; nil when never read.
	AccessedAt *time.Time
	// Source is "publish" or "upstream" (copied from the retired Java service).
	Source string
	// PublishedBy is the publisher's token subject; "" for a copy.
	PublishedBy string
}

// DistTag is one dist-tag of a package.
type DistTag struct {
	Package   string
	Tag       string
	Version   string
	UpdatedAt time.Time
}

// ErrNoSuchVersion: the version has no row.
var ErrNoSuchVersion = errors.New("npm: no such version")

// TaggedError: Delete refused a version because a dist-tag names it.
type TaggedError struct{ Package, Version, Tag string }

func (e *TaggedError) Error() string {
	return "refusing to collect " + e.Package + "@" + e.Version + " — the " + e.Tag +
		" dist-tag names it, and a dist-tag pointing at a version the packument no longer lists is a broken package"
}

func optionalTime(t pgtype.Timestamptz) *time.Time {
	if !t.Valid {
		return nil
	}
	return &t.Time
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// Packages lists the packages of a repository by name (byte order), each
// with its number of versions and its latest tag.
func Packages(ctx context.Context, db store.DBTX, repository string) ([]Package, error) {
	rows, err := store.New(db).NpmListPackages(ctx, repository)
	if err != nil {
		return nil, err
	}
	out := make([]Package, 0, len(rows))
	for _, r := range rows {
		out = append(out, Package{Name: r.PackageName, VersionCount: r.VersionCount, Latest: r.Latest})
	}
	return out, nil
}

// Versions lists the versions of one package by version text (byte order,
// not semver). An unknown package is an empty list.
func Versions(ctx context.Context, db store.DBTX, repository, pkg string) ([]Version, error) {
	rows, err := store.New(db).NpmListVersions(ctx, store.NpmListVersionsParams{Repository: repository, PackageName: pkg})
	if err != nil {
		return nil, err
	}
	out := make([]Version, 0, len(rows))
	for _, r := range rows {
		out = append(out, Version{
			Repository: r.Repository, Package: r.PackageName, Version: r.Version, TarballPath: r.TarballPath,
			SizeBytes: r.SizeBytes, SHA256: r.Sha256, Integrity: r.Integrity, Shasum: r.Shasum,
			PublishedAt: r.CreatedAt.Time, StoredAt: r.StoredAt.Time, AccessedAt: optionalTime(r.AccessedAt),
			Source: r.Source, PublishedBy: deref(r.PublishedBy),
		})
	}
	return out, nil
}

// RepositoryVersions lists every version of a repository, by package and
// version: the GC's candidates.
func RepositoryVersions(ctx context.Context, db store.DBTX, repository string) ([]Version, error) {
	rows, err := store.New(db).NpmListRepositoryVersions(ctx, repository)
	if err != nil {
		return nil, err
	}
	out := make([]Version, 0, len(rows))
	for _, r := range rows {
		out = append(out, Version{
			Repository: r.Repository, Package: r.PackageName, Version: r.Version, TarballPath: r.TarballPath,
			SizeBytes: r.SizeBytes, SHA256: r.Sha256, Integrity: r.Integrity, Shasum: r.Shasum,
			PublishedAt: r.CreatedAt.Time, StoredAt: r.StoredAt.Time, AccessedAt: optionalTime(r.AccessedAt),
			Source: r.Source, PublishedBy: deref(r.PublishedBy),
		})
	}
	return out, nil
}

// Manifest returns a version's manifest as published (the package.json with
// what npm adds), as compact JSON: the keep closure reads dependencies,
// peerDependencies and optionalDependencies from it. ErrNoSuchVersion when
// there is no row.
func Manifest(ctx context.Context, db store.DBTX, repository, pkg, version string) (json.RawMessage, error) {
	raw, err := store.New(db).NpmGetManifest(ctx, store.NpmGetManifestParams{Repository: repository, PackageName: pkg, Version: version})
	if isNoRows(err) {
		return nil, ErrNoSuchVersion
	}
	return json.RawMessage(raw), err
}

// DistTags lists the dist-tags of one package, by tag.
func DistTags(ctx context.Context, db store.DBTX, repository, pkg string) ([]DistTag, error) {
	rows, err := store.New(db).NpmListDistTags(ctx, store.NpmListDistTagsParams{Repository: repository, PackageName: pkg})
	if err != nil {
		return nil, err
	}
	out := make([]DistTag, 0, len(rows))
	for _, r := range rows {
		out = append(out, DistTag{Package: pkg, Tag: r.Tag, Version: r.Version, UpdatedAt: r.UpdatedAt.Time})
	}
	return out, nil
}

// RepositoryDistTags lists every dist-tag of a repository, by package and
// tag: the GC reads them once per run.
func RepositoryDistTags(ctx context.Context, db store.DBTX, repository string) ([]DistTag, error) {
	rows, err := store.New(db).NpmListRepositoryDistTags(ctx, repository)
	if err != nil {
		return nil, err
	}
	out := make([]DistTag, 0, len(rows))
	for _, r := range rows {
		out = append(out, DistTag{Package: r.PackageName, Tag: r.Tag, Version: r.Version, UpdatedAt: r.UpdatedAt.Time})
	}
	return out, nil
}

// DeleteDistTag removes one dist-tag and reports whether it was there. The
// purge removes the tags that name a version before it deletes the version.
// No route does this.
func DeleteDistTag(ctx context.Context, d *app.Deps, repository, pkg, tag string) (bool, error) {
	var n int64
	err := (&registry{d: d}).inTx(ctx, func(q *store.Queries) error {
		if err := q.NpmLockPackage(ctx, store.NpmLockPackageParams{Repository: repository, PackageName: pkg}); err != nil {
			return err
		}
		var err error
		n, err = q.NpmDeleteDistTag(ctx, store.NpmDeleteDistTagParams{Repository: repository, PackageName: pkg, Tag: tag})
		return err
	})
	return n > 0, err
}

// Delete removes one version: its row, its content hash, the tarball's
// stored_file row and the tarball file, and leaves a tombstone with the
// tarball's SHA-256. After it the version may be published again only with
// the same bytes. The rows go in one transaction, the file after it.
//
// ErrNoSuchVersion (wrapped): there is no such version. *TaggedError: a
// dist-tag names the version; nothing was deleted. Delete asks no pin and no
// grace window: that is the caller's rule.
func Delete(ctx context.Context, d *app.Deps, repository, pkg, version string) error {
	return deleteVersion(ctx, d, repository, pkg, version, true)
}

// DeleteProxyVersion removes one cached proxy version without writing a tombstone.
func DeleteProxyVersion(ctx context.Context, d *app.Deps, repository, pkg, version string) error {
	return deleteVersion(ctx, d, repository, pkg, version, false)
}

func deleteVersion(ctx context.Context, d *app.Deps, repository, pkg, version string, tombstone bool) error {
	path := ""
	err := (&registry{d: d}).inTx(ctx, func(q *store.Queries) error {
		if err := q.NpmLockPackage(ctx, store.NpmLockPackageParams{Repository: repository, PackageName: pkg}); err != nil {
			return err
		}
		row, err := q.NpmGetVersion(ctx, store.NpmGetVersionParams{Repository: repository, PackageName: pkg, Version: version})
		if isNoRows(err) {
			return fmt.Errorf("%w %s@%s to collect", ErrNoSuchVersion, pkg, version)
		}
		if err != nil {
			return err
		}
		tags, err := q.NpmTagsNaming(ctx, store.NpmTagsNamingParams{Repository: repository, PackageName: pkg, Version: version})
		if err != nil {
			return err
		}
		if len(tags) > 0 {
			return &TaggedError{Package: pkg, Version: version, Tag: tags[0]}
		}
		if tombstone {
			sha := row.Sha256
			if err := q.NpmInsertTombstone(ctx, store.NpmInsertTombstoneParams{Repository: repository, PackageName: pkg, Version: version, TarballSha256: &sha}); err != nil {
				return err
			}
			if _, err := q.ContenthashDelete(ctx, store.ContenthashDeleteParams{
				Repository: repository, Ecosystem: contenthash.NPM, PackageName: pkg, Version: version,
			}); err != nil { // what contenthash.Delete runs, in this transaction
				return err
			}
		}
		if _, err := q.NpmDeleteVersion(ctx, store.NpmDeleteVersionParams{Repository: repository, PackageName: pkg, Version: version}); err != nil {
			return err
		}
		if _, err := q.DeleteStoredFile(ctx, row.TarballPath); err != nil {
			return err
		}
		path = row.TarballPath
		return nil
	})
	if err != nil {
		return err
	}
	// The row is gone, so the file is not served any more. The file follows
	// unless a publish took the path again (files.RemoveOrphan); a file left
	// by a failure here has no row: the next publish of the path replaces it.
	return d.Files.RemoveOrphan(ctx, path)
}

// hashRegistry tells the content-hash reads which versions of the hosted
// repository "npm" are published (contenthash.Provide). Dist-tags do not
// count. It reads the local store only.
type hashRegistry struct{}

func (hashRegistry) Has(ctx context.Context, d *app.Deps, name, version string) (bool, error) {
	_, err := d.Queries().NpmGetManifest(ctx, store.NpmGetManifestParams{
		Repository: contenthash.RepositoryOf(contenthash.NPM), PackageName: name, Version: version,
	})
	if isNoRows(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// A version whose tarball is gone from the volume is not published: a
	// CI run publishes it again and the publish puts the file back.
	pkg, err := parsePackage(name)
	if err != nil {
		return false, nil
	}
	path, err := tarballPath(contenthash.RepositoryOf(contenthash.NPM), pkg, version)
	if err != nil {
		return false, nil
	}
	return d.Volume.Exists(path)
}

func (hashRegistry) Versions(ctx context.Context, d *app.Deps, name string) ([]string, error) {
	versions, err := Versions(ctx, d.DB, contenthash.RepositoryOf(contenthash.NPM), name)
	out := make([]string, 0, len(versions))
	for _, v := range versions {
		out = append(out, v.Version)
	}
	return out, err
}

// Less: semver precedence; a version that is not semver is lowest.
func (hashRegistry) Less(a, b string) bool { return CompareVersions(a, b) < 0 }

// counter gives the figures of an npm repository in the repository list:
// its packages, and the bytes of its tarballs with the same bytes counted
// once.
func counter(d *app.Deps) app.Counter {
	return func(ctx context.Context, repository string) (items, sizeBytes int64, err error) {
		q := d.Queries()
		if items, err = q.NpmCountPackages(ctx, repository); err != nil {
			return 0, 0, err
		}
		sizeBytes, err = q.NpmTarballBytes(ctx, repository)
		return items, sizeBytes, err
	}
}
