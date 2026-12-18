package apk

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

// Entry is one published APK version, as the GC, the explorer and the
// public side read it.
type Entry struct {
	Repository, Name, Version string
	// Path is the file on the volume, relative to its root.
	Path string
	// SHA256 is lower-case hex; the wire digest is "sha256:" + SHA256.
	SHA256    string
	SizeBytes int64
	// VersionCode is the package's versionCode, as the publisher sent it.
	VersionCode int64
	// CertificateSHA256 is the signing certificate's SHA-256, 64 lower-case hex.
	CertificateSHA256 string
	// PublishedAt orders the versions: the newest is "latest".
	PublishedAt time.Time
	// AccessedAt is the last GET or HEAD; nil means never read.
	AccessedAt *time.Time
	// StoredAt is when the bytes arrived on this volume (the GC grace
	// window). Zero from Versions, Latest and Find, which do not read the
	// file row.
	StoredAt time.Time
	// Source is "publish".
	Source string
}

// List returns every version of the repository, by name (byte order),
// newest first within a name, with the file's StoredAt.
func List(ctx context.Context, db store.DBTX, repository string) ([]Entry, error) {
	rows, err := store.New(db).ApkListFiles(ctx, repository)
	if err != nil {
		return nil, err
	}
	out := make([]Entry, 0, len(rows))
	for _, r := range rows {
		e := entryOf(store.ApkFile{
			Repository: r.Repository, Name: r.Name, Version: r.Version, Path: r.Path, Sha256: r.Sha256, SizeBytes: r.SizeBytes,
			VersionCode: r.VersionCode, CertificateSha256: r.CertificateSha256, PublishedAt: r.PublishedAt, AccessedAt: r.AccessedAt, Source: r.Source,
		})
		e.StoredAt = r.StoredAt.Time
		out = append(out, e)
	}
	return out, nil
}

// Versions returns the versions of one name, newest first. An unknown name
// is an empty list.
func Versions(ctx context.Context, db store.DBTX, repository, name string) ([]Entry, error) {
	rows, err := store.New(db).ApkListVersions(ctx, store.ApkListVersionsParams{Repository: repository, Name: name})
	if err != nil {
		return nil, err
	}
	out := make([]Entry, 0, len(rows))
	for _, r := range rows {
		out = append(out, entryOf(r))
	}
	return out, nil
}

// Latest returns the newest version of one name by publish time, and false
// when the name has none.
func Latest(ctx context.Context, db store.DBTX, repository, name string) (Entry, bool, error) {
	row, err := store.New(db).ApkLatest(ctx, store.ApkLatestParams{Repository: repository, Name: name})
	if errors.Is(err, pgx.ErrNoRows) {
		return Entry{}, false, nil
	}
	if err != nil {
		return Entry{}, false, err
	}
	return entryOf(row), true, nil
}

// Find returns one version, and false when it is not stored here.
func Find(ctx context.Context, db store.DBTX, repository, name, version string) (Entry, bool, error) {
	row, err := store.New(db).ApkGetFile(ctx, store.ApkGetFileParams{Repository: repository, Name: name, Version: version})
	if errors.Is(err, pgx.ErrNoRows) {
		return Entry{}, false, nil
	}
	if err != nil {
		return Entry{}, false, err
	}
	return entryOf(row), true, nil
}

// Delete removes one version: the rows first (the stored_file row takes the
// apk_file row with it), then the file. It reports whether the version was
// there. There is no tombstone: the version may be published again.
func Delete(ctx context.Context, d *app.Deps, repository, name, version string) (bool, error) {
	e, ok, err := Find(ctx, d.DB, repository, name, version)
	if err != nil || !ok {
		return false, err
	}
	return d.Files.Delete(ctx, e.Path)
}

// DeleteIf is Delete with a last check under the file row's lock, for the
// GC. allow gets the version as it is stored now, with StoredAt. When allow
// returns an error, nothing is deleted and that error is returned. The row
// and the file go in one transaction, so the version is deleted whole or
// not at all. A nil allow deletes always.
func DeleteIf(ctx context.Context, d *app.Deps, repository, name, version string, allow func(Entry) error) (bool, error) {
	tx, err := d.DB.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	q := store.New(tx)
	key := store.ApkGetFileParams{Repository: repository, Name: name, Version: version}
	seen, err := q.ApkGetFile(ctx, key)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	file, err := q.LockStoredFile(ctx, seen.Path)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// Read the row again under the lock: it may have gone and come back
	// (a delete, then a new publish) while this waited.
	row, err := q.ApkGetFile(ctx, key)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if allow != nil {
		e := entryOf(row)
		e.StoredAt = file.StoredAt.Time
		if err := allow(e); err != nil {
			return false, err
		}
	}
	if _, err := q.DeleteStoredFile(ctx, row.Path); err != nil { // the apk_file row goes with it
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	// The row is gone; the file follows, unless a publish took the path
	// again (files.RemoveOrphan). A file left behind has no row.
	return true, d.Files.RemoveOrphan(ctx, row.Path)
}

func entryOf(r store.ApkFile) Entry {
	return Entry{
		Repository: r.Repository, Name: r.Name, Version: r.Version, Path: r.Path, SHA256: r.Sha256, SizeBytes: r.SizeBytes,
		VersionCode: r.VersionCode, CertificateSHA256: r.CertificateSha256,
		PublishedAt: r.PublishedAt.Time, AccessedAt: optionalTime(r.AccessedAt), Source: r.Source,
	}
}

func optionalTime(t pgtype.Timestamptz) *time.Time {
	if !t.Valid {
		return nil
	}
	return &t.Time
}
