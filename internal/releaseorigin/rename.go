package releaseorigin

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
	eventstream "qits.wohlben.eu/qits-eventstream-golib"
)

// release_origin keeps the name a repository had at the release. The renames
// stand beside it, one row per renamed repository, and the reads show the
// present name (qits-5162). They are joined by the repository's id alone, never
// by a name, which another repository may have by now: a row whose event is no
// longer in the log has no id, and shows the name of its release.

// RenameEventName is the event qits-githost publishes for each rename. An
// archive and an unarchive rename the repository and send it too.
const RenameEventName = "RepositoryRenamed"

// Rename is the name a repository was given.
type Rename struct {
	RepositoryID, Name string
	// At is when the event occurred: the latest rename counts.
	At time.Time
}

// readRename decodes a RepositoryRenamed. ok is false when there is nothing to
// keep, which settles the event as in read.
func readRename(d *app.Deps, f eventstream.Frame) (Rename, bool) {
	var p struct {
		RepositoryID text `json:"repositoryId"`
		NewName      text `json:"newName"`
	}
	if err := f.Decode(&p); err != nil {
		d.Log.Warn(fmt.Sprintf("%s %s has an unreadable payload: %v", f.Name, f.ID, err))
		return Rename{}, false
	}
	id, name := optional(string(p.RepositoryID)), optional(string(p.NewName))
	if id == nil || name == nil {
		return Rename{}, false
	}
	if why := unstorable(Origin{RepositoryID: id, RepositoryName: name}); why != "" {
		d.Log.Warn(fmt.Sprintf("%s %s cannot be stored and is skipped: %s", f.Name, f.ID, why))
		return Rename{}, false
	}
	return Rename{RepositoryID: *id, Name: *name, At: f.OccurredAt}, true
}

// RecordRename keeps the name, unless a later rename of the repository is known.
func RecordRename(ctx context.Context, d *app.Deps, r Rename) error {
	return d.Queries().ReleaseOriginRename(ctx, store.ReleaseOriginRenameParams{
		RepositoryID: r.RepositoryID, Name: r.Name, RenamedAt: pgtype.Timestamptz{Time: r.At, Valid: true},
	})
}
