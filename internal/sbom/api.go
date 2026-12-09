package sbom

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

// Entry is one stored document, as the GC and the explorer read it.
type Entry struct {
	Repository, PackageType, PackageName, Version string
	// Path is the file on the volume, relative to its root.
	Path string
	// SHA256 is lower-case hex; the wire digest is "sha256:" + SHA256.
	SHA256      string
	SizeBytes   int64
	SpecVersion string
	CreatedAt   time.Time
	// AccessedAt is the last GET or HEAD; nil means never read.
	AccessedAt *time.Time
	// StoredAt is when the bytes arrived on this volume (the GC grace
	// window). Zero from Versions and Find, which do not read the file row.
	StoredAt time.Time
	// Source is "publish" or "upstream" (copied from the Java service).
	Source string
}

// List returns every document of the repository, by type and name, newest
// first within a package, with the file's StoredAt.
func List(ctx context.Context, db store.DBTX, repository string) ([]Entry, error) {
	rows, err := store.New(db).SbomListDocuments(ctx, repository)
	if err != nil {
		return nil, err
	}
	out := make([]Entry, 0, len(rows))
	for _, r := range rows {
		out = append(out, Entry{
			Repository: r.Repository, PackageType: r.PackageType, PackageName: r.PackageName, Version: r.Version,
			Path: r.Path, SHA256: r.Sha256, SizeBytes: r.SizeBytes, SpecVersion: r.SpecVersion,
			CreatedAt: r.CreatedAt.Time, AccessedAt: optionalTime(r.AccessedAt), StoredAt: r.StoredAt.Time, Source: r.Source,
		})
	}
	return out, nil
}

// Versions returns the documents of one package in the seeded repository,
// newest first. Only what is stored here: the Java service is not asked.
func Versions(ctx context.Context, db store.DBTX, packageType, packageName string) ([]Entry, error) {
	rows, err := store.New(db).SbomListVersions(ctx, store.SbomListVersionsParams{Repository: Repository, PackageType: packageType, PackageName: packageName})
	if err != nil {
		return nil, err
	}
	out := make([]Entry, 0, len(rows))
	for _, r := range rows {
		out = append(out, entryOf(r))
	}
	return out, nil
}

// Find returns one document of the seeded repository, and false when it is
// not stored here.
func Find(ctx context.Context, db store.DBTX, packageType, packageName, version string) (Entry, bool, error) {
	row, err := store.New(db).SbomGetDocument(ctx, store.SbomGetDocumentParams{
		Repository: Repository, PackageType: packageType, PackageName: packageName, Version: version,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return Entry{}, false, nil
	}
	if err != nil {
		return Entry{}, false, err
	}
	return entryOf(row), true, nil
}

// Has reports whether a document for the version is stored here.
func Has(ctx context.Context, db store.DBTX, packageType, packageName, version string) (bool, error) {
	_, ok, err := Find(ctx, db, packageType, packageName, version)
	return ok, err
}

// Delete removes one document of the seeded repository: the rows first (the
// stored_file row takes the sbom_document row with it), then the file. It
// reports whether the document was there. There is no tombstone.
func Delete(ctx context.Context, d *app.Deps, packageType, packageName, version string) (bool, error) {
	e, ok, err := Find(ctx, d.DB, packageType, packageName, version)
	if err != nil || !ok {
		return false, err
	}
	return d.Files.Delete(ctx, e.Path)
}

// Open opens the stored document of an entry for reading (an Entry from
// List, Versions or Find). It does not move accessed_at: the keep closures
// of the GC read documents with it, and a GC read is not a use. The caller
// closes the file.
func Open(d *app.Deps, e Entry) (*os.File, error) {
	f, _, err := d.Volume.OpenFile(e.Path)
	return f, err
}

func entryOf(r store.SbomDocument) Entry {
	return Entry{
		Repository: r.Repository, PackageType: r.PackageType, PackageName: r.PackageName, Version: r.Version,
		Path: r.Path, SHA256: r.Sha256, SizeBytes: r.SizeBytes, SpecVersion: r.SpecVersion,
		CreatedAt: r.CreatedAt.Time, AccessedAt: optionalTime(r.AccessedAt), Source: r.Source,
	}
}

func optionalTime(t pgtype.Timestamptz) *time.Time {
	if !t.Valid {
		return nil
	}
	return &t.Time
}
