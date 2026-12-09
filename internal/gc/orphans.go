package gc

import (
	"context"
	"errors"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

// THE ORPHAN SWEEP: the volume and the rows, walked together.
//
// It replaces the Java service's blob census. There, bytes were shared
// blobs, and a blob that lost its last row was found by reading every table
// that names one. Two defects came with that: a blob whose row went outside
// a plan (the application purge) was never freed, and the census could miss
// a row that a publish committed after it.
//
// Here a file belongs to one stored_file row, and the families delete a row
// and its file together. So the only faults left are the two this sweep
// looks for, in every repository of a plain family (everything but OCI,
// whose store sweeps itself):
//
//   - a file with no row (a crash between the unlink and the row, or a
//     publish that failed after its file was in place): removed, once it is
//     older than the grace window. A younger one may be a publish on its way;
//   - a row with no file: reported, never dropped. Dropping it would hide a
//     lost artifact, and a person must look.
//
// No race with a publish: before a file is removed, its path is claimed in
// stored_file inside a transaction that is always rolled back. A publish of
// the same path inserts that row first (files.Publish), so it waits for the
// claim, and puts its file in place only after the old one is gone. And when
// the publish was first, the claim finds its row and the file stays.
//
// A file in a directory that belongs to no repository row is counted and
// never removed: nothing says whose it is.

// reportedPaths is how many paths of each kind a report lists.
const reportedPaths = 200

const untouchableReason = "rows whose file is not on the volume: reported, and never dropped by a sweep. Nothing else is out of a sweep's reach in this store: a file with no row is removed once it is older than the grace window (see orphans)"

// orphansFound is the result of one walk.
type orphansFound struct {
	orphanReport
	// missing are the rows with no file.
	missing []store.GcListRepositoryFilesRow
}

// pool is the "untouchable" section of a report.
func (f orphansFound) pool() untouchablePool {
	pool := untouchablePool{Reason: untouchableReason, BlobCount: len(f.missing), BlobIDs: []string{}}
	for _, row := range f.missing {
		pool.Bytes += row.SizeBytes
		pool.BlobIDs = append(pool.BlobIDs, row.Sha256)
	}
	sort.Strings(pool.BlobIDs)
	report := f.orphanReport
	pool.Orphans = &report
	return pool
}

// orphans walks every plain repository. With remove it deletes the files
// that have no row and are older than the grace window; without, it only
// counts them. It never fails: an error ends the walk and is in the report.
func (g *GC) orphans(ctx context.Context, grace engine.Grace, remove bool) orphansFound {
	found := orphansFound{orphanReport: orphanReport{RemovedPaths: []string{}, RowsWithoutFile: []string{}}}
	if err := g.walkOrphans(ctx, grace, remove, &found); err != nil {
		found.Error = text(err.Error())
		g.d.Log.Warn("gc: the orphan walk failed; its figures are partial", "error", err)
	}
	sort.Strings(found.RowsWithoutFile)
	for _, row := range found.missing {
		g.d.Log.Warn("gc: a row has no file on the volume; it is reported and kept", "path", row.Path)
	}
	return found
}

func (g *GC) walkOrphans(ctx context.Context, grace engine.Grace, remove bool, found *orphansFound) error {
	d := g.d
	rows, err := d.Queries().ListRepositories(ctx)
	if err != nil {
		return err
	}
	// owner: "<type dir>/<repository>" -> repository name, for the plain types.
	owner := map[string]string{}
	var dirs []string
	seenDir := map[string]bool{}
	for _, t := range repositories.Types {
		if t.Key != repositories.OCIImages.Key && !seenDir[t.Dir] {
			seenDir[t.Dir] = true
			dirs = append(dirs, t.Dir)
		}
	}
	sort.Strings(dirs)
	for _, row := range rows {
		if t, ok := repositories.TypeOf(row.Type); ok && t.Key != repositories.OCIImages.Key {
			owner[t.Dir+"/"+row.Name] = row.Name
		}
	}

	visited := map[string]bool{}
	for _, dir := range dirs {
		var (
			current string                                    // "<dir>/<repository>" being walked
			known   map[string]store.GcListRepositoryFilesRow // its rows not yet seen on the volume
			owned   bool
		)
		// leave closes one repository directory: the rows the walk did not
		// meet have no file.
		leave := func() {
			for _, row := range known {
				g.missingRow(row, found)
			}
			known = nil
		}
		err := d.Volume.Walk(dir, func(info blobfs.Info) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			parts := strings.SplitN(info.Rel, "/", 3)
			if len(parts) < 3 {
				// A file directly in the type directory: no repository.
				found.Unowned++
				found.UnownedBytes += info.Size
				return nil
			}
			if key := parts[0] + "/" + parts[1]; key != current {
				leave()
				current = key
				var name string
				if name, owned = owner[key]; owned {
					visited[key] = true
					list, err := d.Queries().GcListRepositoryFiles(ctx, name)
					if err != nil {
						return err
					}
					known = make(map[string]store.GcListRepositoryFilesRow, len(list))
					for _, row := range list {
						known[row.Path] = row
					}
				}
			}
			if !owned {
				found.Unowned++
				found.UnownedBytes += info.Size
				return nil
			}
			if _, has := known[info.Rel]; has {
				delete(known, info.Rel)
				return nil
			}
			return g.orphanFile(ctx, owner[current], info, grace, remove, found)
		})
		leave()
		if err != nil {
			return err
		}
	}
	// A repository with rows and no directory at all: every row lacks its file.
	for key, name := range owner {
		if visited[key] {
			continue
		}
		list, err := d.Queries().GcListRepositoryFiles(ctx, name)
		if err != nil {
			return err
		}
		for _, row := range list {
			g.missingRow(row, found)
		}
	}
	return nil
}

// missingRow reports a row whose file the walk did not meet. It looks once
// more: the row may be newer than the walk of its directory, or its path may
// lie outside the repository's directory.
func (g *GC) missingRow(row store.GcListRepositoryFilesRow, found *orphansFound) {
	if there, err := g.d.Volume.Exists(row.Path); err != nil || there {
		return
	}
	found.missing = append(found.missing, row)
	if len(found.RowsWithoutFile) < reportedPaths {
		found.RowsWithoutFile = append(found.RowsWithoutFile, row.Path)
	} else {
		found.Truncated = true
	}
}

// orphanFile handles one file that no row named when its repository's rows
// were read.
func (g *GC) orphanFile(ctx context.Context, repository string, info blobfs.Info, grace engine.Grace, remove bool, found *orphansFound) error {
	d := g.d
	tx, err := d.DB.Begin(ctx)
	if err != nil {
		return err
	}
	// Always rolled back: the claim is a lock, never a row.
	defer tx.Rollback(context.WithoutCancel(ctx))
	q := store.New(tx)
	// The path lock first, then the row: the order of a publish
	// (files.Files), so the two cannot wait on each other.
	if err := q.LockPath(ctx, info.Rel); err != nil {
		return err
	}
	if _, err := q.GcClaimPath(ctx, store.GcClaimPathParams{Path: info.Rel, Repository: repository}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // a row came since the list: not an orphan
		}
		return err
	}
	// Under the claim no publish can put a file here. Look at the file as it is now.
	now, err := d.Volume.Stat(info.Rel)
	if errors.Is(err, blobfs.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	found.FilesWithoutRow++
	found.FilesWithoutRowBytes += now.Size
	if grace.Young(now.ModTime) {
		found.WithheldByGraceWindow++
		found.WithheldBytes += now.Size
		return nil
	}
	if remove {
		// In this transaction, under the path lock and the claim: no other
		// transaction, so no second lock this one would wait for.
		if err := d.Volume.Delete(info.Rel); err != nil {
			return err
		}
		d.Log.Info("gc: removed a file that no row names", "path", info.Rel, "bytes", now.Size)
	}
	found.Removed++
	found.RemovedBytes += now.Size
	if len(found.RemovedPaths) < reportedPaths {
		found.RemovedPaths = append(found.RemovedPaths, info.Rel)
	} else {
		found.Truncated = true
	}
	return nil
}
