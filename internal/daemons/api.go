package daemons

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

// Entry is one published daemon binary, as the GC and the explorer read it.
type Entry struct {
	Repository, Name, Version string
	// Path is the file on the volume, relative to its root.
	Path string
	// SHA256 is lower-case hex; the wire digest is "sha256:" + SHA256.
	SHA256    string
	SizeBytes int64
	// PublishedAt orders the versions: the newest is "latest".
	PublishedAt time.Time
	// AccessedAt is the last GET or HEAD; nil means never read.
	AccessedAt *time.Time
	// StoredAt is when the bytes arrived on this volume (the GC grace
	// window). Zero from Versions and Find, which do not read the file row.
	StoredAt time.Time
	// Source is "publish" or "upstream" (copied from the Java service).
	Source string
}

// List returns every binary of the repository, by name (byte order), newest
// first within a name, with the file's StoredAt.
func List(ctx context.Context, db store.DBTX, repository string) ([]Entry, error) {
	rows, err := store.New(db).DaemonsListBinaries(ctx, repository)
	if err != nil {
		return nil, err
	}
	out := make([]Entry, 0, len(rows))
	for _, r := range rows {
		out = append(out, Entry{
			Repository: r.Repository, Name: r.Name, Version: r.Version, Path: r.Path, SHA256: r.Sha256, SizeBytes: r.SizeBytes,
			PublishedAt: r.PublishedAt.Time, AccessedAt: optionalTime(r.AccessedAt), StoredAt: r.StoredAt.Time, Source: r.Source,
		})
	}
	return out, nil
}

// Names returns the daemon names of the repository, in byte order.
func Names(ctx context.Context, db store.DBTX, repository string) ([]string, error) {
	all, err := List(ctx, db, repository)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range all {
		if len(names) == 0 || names[len(names)-1] != e.Name {
			names = append(names, e.Name)
		}
	}
	return names, nil
}

// Versions returns the versions of one daemon, newest first. An unknown
// daemon is an empty list.
func Versions(ctx context.Context, db store.DBTX, repository, name string) ([]Entry, error) {
	rows, err := store.New(db).DaemonsListVersions(ctx, store.DaemonsListVersionsParams{Repository: repository, Name: name})
	if err != nil {
		return nil, err
	}
	out := make([]Entry, 0, len(rows))
	for _, r := range rows {
		out = append(out, entryOf(r))
	}
	return out, nil
}

// Find returns one version, and false when it is not stored here.
func Find(ctx context.Context, db store.DBTX, repository, name, version string) (Entry, bool, error) {
	row, err := store.New(db).DaemonsGetBinary(ctx, store.DaemonsGetBinaryParams{Repository: repository, Name: name, Version: version})
	if errors.Is(err, pgx.ErrNoRows) {
		return Entry{}, false, nil
	}
	if err != nil {
		return Entry{}, false, err
	}
	return entryOf(row), true, nil
}

// Has reports whether the version is stored here (the SBOM keep rule asks).
func Has(ctx context.Context, db store.DBTX, repository, name, version string) (bool, error) {
	_, ok, err := Find(ctx, db, repository, name, version)
	return ok, err
}

// Delete removes one version: the rows first (the stored_file row takes the
// daemons_binary row with it), then the file. It reports whether the version
// was there. There is no tombstone: the version may be published again.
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
	key := store.DaemonsGetBinaryParams{Repository: repository, Name: name, Version: version}
	seen, err := q.DaemonsGetBinary(ctx, key)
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
	row, err := q.DaemonsGetBinary(ctx, key)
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
	if _, err := q.DeleteStoredFile(ctx, row.Path); err != nil { // the daemons_binary row goes with it
		return false, err
	}
	// The file goes before the commit. A publish of the same path waits on
	// the deleted row until then, so it cannot lose its new file to this delete.
	if err := d.Volume.Delete(row.Path); err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}

func entryOf(r store.DaemonsBinary) Entry {
	return Entry{
		Repository: r.Repository, Name: r.Name, Version: r.Version, Path: r.Path, SHA256: r.Sha256, SizeBytes: r.SizeBytes,
		PublishedAt: r.PublishedAt.Time, AccessedAt: optionalTime(r.AccessedAt), Source: r.Source,
	}
}

func optionalTime(t pgtype.Timestamptz) *time.Time {
	if !t.Valid {
		return nil
	}
	return &t.Time
}
