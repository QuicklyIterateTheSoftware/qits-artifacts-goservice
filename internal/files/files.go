// Package files joins the volume and the stored_file table, so every family
// publishes, reads and deletes a file in the same order and two writers stay
// safe.
//
// The rules it keeps:
//   - The row decides. A file is served only when its stored_file row
//     exists; the first writer of a row wins a path.
//   - A publish stages the bytes first (blobfs.Stage), then, in ONE database
//     transaction: inserts the row, runs the family's own row work, moves the
//     staged file into place, commits. A crash at any point leaves either
//     nothing visible, or a file with no row, which the next publish of that
//     path replaces and the GC removes.
//   - A delete removes the row first, then the file.
package files

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

// Where a file came from.
const (
	SourcePublish  = "publish"  // a client published it to this service
	SourceUpstream = "upstream" // copied from the Java service on a read
)

// ErrNotFound: no row for the path. (A row whose file is gone is an error,
// not a miss: do not turn it into a 404.)
var ErrNotFound = errors.New("files: no such file")

// DB is the database: queries and transactions.
type DB interface {
	store.DBTX
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Files is the store of files with rows.
type Files struct {
	Volume *blobfs.Store
	DB     DB
}

// New describes one file to publish.
type New struct {
	// Path is relative to the volume root; build it with blobfs.Join.
	Path string
	// Repository is the repository row the file belongs to.
	Repository string
	// ContentType, PublishedBy: optional.
	ContentType, PublishedBy string
	// Source is SourcePublish (default) or SourceUpstream.
	Source string
	// Meta are optional key-values about this file.
	Meta map[string]string
}

// Outcome says what a publish did.
type Outcome int

const (
	// Created: the path was free; the file and its row are stored.
	Created Outcome = iota
	// Same: the path holds the same bytes already. Nothing changed (stored_at
	// stays); answer the success status.
	Same
	// Different: the path holds other bytes. Nothing changed; the family
	// answers its refusal (403 on maven, npm and go).
	Different
	// Replaced: only from Replace: the path held other bytes and now holds these.
	Replaced
)

// Publish stores the staged file at f.Path unless the path is taken: the
// first writer wins. within, when set, runs in the same transaction after
// the row is inserted and before the file moves into place: the family
// writes its own rows there, and an error from it undoes everything. It is
// called only for a Created outcome.
//
// The temp file is always consumed or discarded. The returned row is the
// path's row after the call (the existing one for Same and Different).
func (s *Files) Publish(ctx context.Context, t *blobfs.Temp, f New, within func(q *store.Queries) error) (Outcome, store.StoredFile, error) {
	return s.put(ctx, t, f, within, false)
}

// Replace stores the staged file at f.Path whatever is there, for the few
// paths a family may overwrite (a Maven -SNAPSHOT file). Same bytes again is
// Same and changes nothing. within runs for Created and Replaced.
func (s *Files) Replace(ctx context.Context, t *blobfs.Temp, f New, within func(q *store.Queries) error) (Outcome, store.StoredFile, error) {
	return s.put(ctx, t, f, within, true)
}

func (s *Files) put(ctx context.Context, t *blobfs.Temp, f New, within func(q *store.Queries) error, replace bool) (Outcome, store.StoredFile, error) {
	defer t.Discard()
	path, err := blobfs.Clean(f.Path)
	if err != nil {
		return 0, store.StoredFile{}, err
	}
	meta := []byte("{}")
	if len(f.Meta) > 0 {
		if meta, err = json.Marshal(f.Meta); err != nil {
			return 0, store.StoredFile{}, err
		}
	}
	source := f.Source
	if source == "" {
		source = SourcePublish
	}
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return 0, store.StoredFile{}, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	q := store.New(tx)
	params := store.InsertStoredFileParams{
		Path: path, Repository: f.Repository, SizeBytes: t.Size(), Sha256: t.SHA256(),
		Sha1: optional(t.Sum(blobfs.SHA1)), Md5: optional(t.Sum(blobfs.MD5)), Sha512: optional(t.Sum(blobfs.SHA512)),
		ContentType: optional(f.ContentType), PublishedBy: optional(f.PublishedBy), Source: source, Meta: meta,
	}
	outcome := Created
	row, existing, taken, err := insertOrLock(ctx, q, params)
	if taken {
		// The path is taken, and its row is locked now. Compare.
		if existing.Sha256 == t.SHA256() {
			return Same, existing, nil
		}
		if !replace {
			return Different, existing, nil
		}
		outcome = Replaced
		row, err = q.ReplaceStoredFile(ctx, store.ReplaceStoredFileParams(params))
	}
	if err != nil {
		return 0, store.StoredFile{}, err
	}
	if within != nil {
		if err := within(q); err != nil {
			return 0, store.StoredFile{}, err
		}
	}
	// This transaction owns the row, so it owns the path: a file found
	// there has no row (a crash left it) or is the one being replaced.
	if err := t.Commit(path, blobfs.Replace); err != nil {
		return 0, store.StoredFile{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		// The file is in place without a row: not served, replaced by the
		// next publish of this path, removed by the GC.
		return 0, store.StoredFile{}, err
	}
	return outcome, row, nil
}

// insertOrLock inserts the row of a free path, or locks the row of a taken
// one (it waits for the row's writer). taken says which.
//
// A delete can remove the row between the two statements; the path is then
// free again, so the insert is tried again.
func insertOrLock(ctx context.Context, q *store.Queries, params store.InsertStoredFileParams) (row, existing store.StoredFile, taken bool, err error) {
	for attempt := 0; ; attempt++ {
		row, err = q.InsertStoredFile(ctx, params)
		if !errors.Is(err, pgx.ErrNoRows) {
			return row, store.StoredFile{}, false, err
		}
		existing, err = q.LockStoredFile(ctx, params.Path)
		if errors.Is(err, pgx.ErrNoRows) && attempt < 10 {
			continue
		}
		return store.StoredFile{}, existing, err == nil, err
	}
}

// Get returns the row of path, or ErrNotFound.
func (s *Files) Get(ctx context.Context, path string) (store.StoredFile, error) {
	path, err := blobfs.Clean(path)
	if err != nil {
		return store.StoredFile{}, ErrNotFound
	}
	row, err := store.New(s.DB).GetStoredFile(ctx, path)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.StoredFile{}, ErrNotFound
	}
	return row, err
}

// Open returns the file at path for serving, with its row: ErrNotFound when
// there is no row. The caller closes the file. Send it with httpkit.SendFile.
func (s *Files) Open(ctx context.Context, path string) (*os.File, store.StoredFile, error) {
	row, err := s.Get(ctx, path)
	if err != nil {
		return nil, store.StoredFile{}, err
	}
	f, _, err := s.Volume.OpenFile(row.Path)
	if err != nil {
		return nil, store.StoredFile{}, err
	}
	return f, row, nil
}

// Delete removes the row of path, then the file and the directories it
// leaves empty. It reports whether there was a row.
func (s *Files) Delete(ctx context.Context, path string) (bool, error) {
	path, err := blobfs.Clean(path)
	if err != nil {
		return false, err
	}
	n, err := store.New(s.DB).DeleteStoredFile(ctx, path)
	if err != nil {
		return false, err
	}
	return n > 0, s.Volume.Delete(path)
}

// Touch moves the file's accessed_at, at most once an hour. The GC reads it.
func (s *Files) Touch(ctx context.Context, path string) error {
	return store.New(s.DB).TouchStoredFile(ctx, path)
}

// Prefix turns a directory path into the prefix argument of
// ListStoredFilesUnder: a trailing slash, and LIKE's wildcards escaped.
func Prefix(dir string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(strings.TrimRight(dir, "/")) + "/"
}

func optional(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}
