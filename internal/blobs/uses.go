package blobs

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

// touchEvery: a read moves accessed_at at most once in this time (the queries
// TouchStoredFile and BlobsTouchRecords).
const touchEvery = time.Hour

// Use is one distinct blob of a repository and when it was last needed.
type Use struct {
	BlobID    string
	SizeBytes int64
	// Path is its file on the volume; "" when only records are here.
	Path string
	// LastUse is never earlier than the last upload or read of the blob.
	LastUse time.Time
}

// Uses lists the distinct blobs of a repository by id: those with a file,
// with records, or with both. It reads no metadata, so it stays small.
func Uses(ctx context.Context, db store.DBTX, repository string) ([]Use, error) {
	rows, err := store.New(db).BlobsUses(ctx, repository)
	if err != nil {
		return nil, err
	}
	out := make([]Use, 0, len(rows))
	for _, row := range rows {
		out = append(out, Use{BlobID: row.BlobID, SizeBytes: row.SizeBytes, Path: row.Path,
			LastUse: lastUse(row.StoredAt, row.FileAccessedAt, row.RecordedAt, row.RecordAccessedAt)})
	}
	return out, nil
}

// lastUse is the latest time a blob may have been stored, uploaded again or
// read. A read inside touchEvery of the recorded one leaves no trace, so an
// access counts as one touchEvery later than recorded.
func lastUse(stored, fileAccessed, recorded, recordAccessed pgtype.Timestamptz) time.Time {
	var last time.Time
	take := func(t pgtype.Timestamptz, slack time.Duration) {
		if t.Valid && t.Time.Add(slack).After(last) {
			last = t.Time.Add(slack)
		}
	}
	take(stored, 0)
	take(recorded, 0)
	take(fileAccessed, touchEvery)
	take(recordAccessed, touchEvery)
	return last
}

// File is a blob's file on the volume.
type File struct {
	Path string
	Size int64
}

// Files finds the files of many blobs of a repository in one query, by blob
// id. An id the repository does not hold is not in the answer.
func Files(ctx context.Context, db store.DBTX, repository string, ids []string) (map[string]File, error) {
	paths := make([]string, 0, len(ids))
	for _, id := range ids {
		if !blobID.MatchString(id) {
			continue
		}
		path, err := pathOf(repository, id)
		if err != nil {
			return nil, err
		}
		paths = append(paths, path)
	}
	rows, err := store.New(db).BlobsFiles(ctx, paths)
	if err != nil {
		return nil, err
	}
	out := make(map[string]File, len(rows))
	for _, row := range rows {
		out[row.Sha256] = File{Path: row.Path, Size: row.SizeBytes}
	}
	return out, nil
}

// Deleted says what DeleteUnused did.
type Deleted int

const (
	// Gone: nothing of the blob was there.
	Gone Deleted = iota
	// InUse: it was used after the given time, so all of it stays.
	InUse
	// Removed: its records, its row and its file are gone.
	Removed
)

// Delete removes a blob from a repository: its records, its stored_file row
// and its file, rows first. It reports whether anything was there. No wire
// route calls it.
func Delete(ctx context.Context, d *app.Deps, repository, id string) (bool, error) {
	did, err := remove(ctx, d, repository, id, nil)
	return did == Removed, err
}

// DeleteUnused is Delete for a blob whose last use is not after since. The
// GC calls it.
//
// The check and the delete are one step for every client. Both hold the
// path lock and the lock on the file's row, and each client writes that row
// before it gets its answer:
//
//   - An upload of the same bytes and a HEAD that came first moved
//     accessed_at (or it is younger than touchEvery): the blob is in use.
//   - An upload that comes later finds no row and stores the bytes again.
//   - A HEAD that comes later finds no row and answers 404.
func DeleteUnused(ctx context.Context, d *app.Deps, repository, id string, since time.Time) (Deleted, error) {
	return remove(ctx, d, repository, id, &since)
}

func remove(ctx context.Context, d *app.Deps, repository, id string, since *time.Time) (Deleted, error) {
	if !blobID.MatchString(id) {
		return Gone, nil
	}
	path, err := pathOf(repository, id)
	if err != nil {
		return Gone, nil
	}
	tx, err := d.DB.Begin(ctx)
	if err != nil {
		return Gone, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	q := store.New(tx)
	// The path lock first, then the row: the order of a publish.
	if err := q.LockPath(ctx, path); err != nil {
		return Gone, err
	}
	file, err := q.LockStoredFile(ctx, path)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return Gone, err
	}
	// Read under the lock, so nothing decided here can change before the commit.
	records, err := q.BlobsRecordUse(ctx, store.BlobsRecordUseParams{Repository: repository, BlobID: id})
	if err != nil {
		return Gone, err
	}
	if file.Path == "" && records.Records == 0 {
		return Gone, nil
	}
	if since != nil && lastUse(file.StoredAt, file.AccessedAt, records.RecordedAt, records.AccessedAt).After(*since) {
		return InUse, nil
	}
	if _, err := q.BlobsDeleteRecords(ctx, store.BlobsDeleteRecordsParams{Repository: repository, BlobID: id}); err != nil {
		return Gone, err
	}
	if _, err := q.DeleteStoredFile(ctx, path); err != nil {
		return Gone, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Gone, err
	}
	// After the commit: RemoveOrphan takes the path lock itself. A stop here
	// leaves a file with no row, which the orphan sweep removes.
	return Removed, d.Files.RemoveOrphan(ctx, path)
}
