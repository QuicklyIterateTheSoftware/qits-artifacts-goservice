package gc

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/pins"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/settings"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
)

// busy is why a second sweep deletes nothing. The Java service had no lock
// around a sweep; this answer is the fail-closed shape its readers know.
const busy = "another sweep or an application purge is running now, in this process or the other one; only one runs at a time"

// sweep runs the GC for real (GcSweepExecutor.sweep):
//
//	read the pins; any source unanswered: abort, delete nothing
//	take the sweep lock; held by another run: abort, delete nothing
//	per type, in the fixed order: plan, then delete the dead identities
//	  (a broken item is listed under "warnings": a kept one keeps its
//	  whole type, an unkept one is collected, an unreadable image
//	  manifest keeps its image's blobs)
//	remove the files that have no row and are older than the grace window
//
// The answer is always a receipt (HTTP 200); "aborted" says that nothing
// was deleted. An error is returned only when the database cannot be asked.
//
// Why a sweep that dies midway leaves a consistent store: nothing is marked
// "running" anywhere. The lock is a Postgres advisory lock on one
// connection, so it ends with the process (the Java service once wedged on
// a RUNNING row a dead process left, qits-1663). Every identity is deleted
// whole by its family's API (rows and files in one step), so a run cut
// between two identities has only done less. A file whose row went and
// whose unlink did not happen is a file with no row: the next run's orphan
// sweep removes it.
func (r *run) sweep(ctx context.Context, supplied *pins.Supplied) (sweepReport, error) {
	p := r.g.read(ctx, r.settings, supplied)
	if blockers := r.blockers(p); len(blockers) > 0 {
		return r.aborted(p, blockers), nil
	}
	pool, ok := r.g.d.DB.(app.Acquirer)
	if !ok {
		return sweepReport{}, errors.New("gc: the database cannot hand out a connection for the sweep lock")
	}
	release, got, err := app.Lock(ctx, pool, engine.SweepLock)
	if err != nil {
		return sweepReport{}, err
	}
	if !got {
		return r.aborted(p, []string{busy}), nil
	}
	defer release()

	d := r.g.d
	executedAt := r.now.Truncate(time.Microsecond)
	grace := engine.GraceAt(executedAt, r.settings.Grace)
	before := r.g.diskNow(ctx)

	claiming := claimants(r.strategies)
	results := []typeSweepResult{}
	var warnings []engine.Warning
	outcome := sweepOutcome{UnlinkedBlobIDs: []string{}}
	for _, t := range registeredTypes() {
		wire := t.Wire()
		result := typeSweepResult{Type: wire, Deleted: []engine.Identity{}, WithheldByGraceWindow: []engine.Identity{}}
		claim := claiming[t.Key]
		switch {
		case len(claim) == 0:
			result.Note = text("no strategy registered for " + wire)
		case len(claim) > 1:
			result.Strategy, result.Error = text(names(claim)), text(collision)
		default:
			st := claim[0]
			result.Strategy = text(st.name())
			plan, err := st.plan(ctx, p)
			if err != nil {
				// The type did not plan, so nothing of it is deleted. The
				// other types still run.
				d.Log.Info("gc sweep: a type refused", "type", wire, "why", message(err))
				result.Error = text(message(err))
				break
			}
			applied, err := st.apply(ctx, plan, grace)
			short := t.Key == repositories.CIBaselines.Key
			r.count(&outcome, plan, applied, !short)
			found := append(append([]engine.Warning{}, plan.Warnings...), applied.Warnings...)
			for _, w := range found {
				d.Log.Warn("gc sweep: a broken item", "type", w.Type, "repository", w.Repository,
					"identity", w.Identity, "problem", w.Problem, "action", w.Action)
			}
			warnings = append(warnings, found...)
			result.Note = noteOf(r.settings, wire, st.note())
			if applied.Deleted != nil {
				result.Deleted = applied.Deleted
			}
			if applied.Withheld != nil {
				result.WithheldByGraceWindow = applied.Withheld
			}
			if short {
				result.DeletedCount, result.WithheldCount = number(len(applied.Deleted)), number(len(applied.Withheld))
				result.KeptCount, result.RemainingCount = number(len(plan.Kept)), number(applied.Remaining)
				result.Deleted, result.WithheldByGraceWindow = firstOf(result.Deleted), firstOf(result.WithheldByGraceWindow)
			}
			lines := applied.Errors
			if err != nil {
				// What went until the failure stays in the receipt.
				lines = append([]string{message(err)}, lines...)
			}
			if len(lines) > 0 {
				result.Error = text(strings.Join(lines, "; "))
			}
			d.Log.Info("gc sweep: a type is done", "type", wire, "deleted", len(applied.Deleted),
				"withheldByGrace", len(applied.Withheld), "remaining", applied.Remaining, "errors", len(lines))
		}
		results = append(results, result)
	}

	// The files no row names. They are not part of any plan: a crash, or a
	// publish that failed after its file was in place, left them.
	found := r.g.orphans(ctx, grace, true)
	outcome.BlobsUnlinked += found.Removed
	outcome.BytesReclaimed += found.RemovedBytes
	outcome.WithheldByGraceWindow += found.WithheldByGraceWindow
	outcome.WithheldBytes += found.WithheldBytes
	sort.Strings(outcome.UnlinkedBlobIDs)

	disk := r.g.diskReport(ctx, before)
	d.Log.Info("gc sweep: done", "unlinked", outcome.BlobsUnlinked, "bytes", outcome.BytesReclaimed,
		"withheldByGrace", outcome.WithheldByGraceWindow, "stillReferenced", outcome.StillReferenced, "alreadyGone", outcome.AlreadyGone)
	return sweepReport{
		ExecutedAt:  httpkit.Instant(executedAt),
		GraceWindow: settings.ISO(r.settings.Grace),
		Pins:        pinSources(p),
		Types:       results,
		Sweep:       outcome,
		Disk:        disk,
		Untouchable: found.pool(),
		RunID:       newRunID(r.now),
		Warnings:    warnings,
	}, nil
}

// count adds one type's delete to the totals of the receipt, and with
// listed the ids of its blobs.
func (r *run) count(outcome *sweepOutcome, plan engine.Plan, applied engine.Applied, listed bool) {
	for _, b := range applied.Freed {
		outcome.BlobsUnlinked++
		outcome.BytesReclaimed += b.Size
		if listed {
			outcome.UnlinkedBlobIDs = append(outcome.UnlinkedBlobIDs, b.ID)
		}
	}
	outcome.AlreadyGone += applied.AlreadyGone
	outcome.StillReferenced += applied.StillReferenced
	// The blobs of the identities that were withheld whole, each once.
	withheld := map[engine.Key]struct{}{}
	for _, id := range applied.Withheld {
		withheld[engine.Key{Repository: id.Repository, Identity: id.Identity}] = struct{}{}
	}
	seen := map[string]struct{}{}
	for _, dead := range plan.Dead {
		if _, ok := withheld[engine.Key{Repository: dead.Repository, Identity: dead.Identity.Identity}]; !ok {
			continue
		}
		for _, b := range dead.Blobs {
			if _, twice := seen[b.Key]; twice {
				continue
			}
			if _, kept := plan.Retained[b.Key]; kept {
				continue
			}
			seen[b.Key] = struct{}{}
			outcome.WithheldByGraceWindow++
			outcome.WithheldBytes += b.Size
		}
	}
}

// aborted is the receipt of a run that deleted nothing
// (GcSweepExecutor.aborted). The orchestrator reads "aborted" first; the
// zero "sweep" section must still be there.
func (r *run) aborted(p *pins.Pins, why []string) sweepReport {
	reason := "the run was aborted before anything was deleted: " + strings.Join(why, "; ")
	r.g.d.Log.Warn("gc sweep aborted", "why", strings.Join(why, "; "))
	types := []typeSweepResult{}
	for _, t := range registeredTypes() {
		types = append(types, typeSweepResult{Type: t.Wire(), Error: text(reason), Deleted: []engine.Identity{}, WithheldByGraceWindow: []engine.Identity{}})
	}
	return sweepReport{
		ExecutedAt:  httpkit.Instant(r.now),
		GraceWindow: settings.ISO(r.settings.Grace),
		Aborted:     text(reason),
		Pins:        pinSources(p),
		Types:       types,
		Sweep:       sweepOutcome{UnlinkedBlobIDs: []string{}},
		Untouchable: untouchablePool{Reason: "not computed: this run aborted before taking a census, and deleted nothing", BlobIDs: []string{}},
		RunID:       newRunID(r.now),
	}
}

// diskFigures are the used bytes of the volume and the size of the database.
type diskFigures struct {
	volume, database int64
	ok               bool
}

func (g *GC) diskNow(ctx context.Context) diskFigures {
	usage, err := g.d.Volume.Usage()
	if err != nil {
		return diskFigures{}
	}
	database, err := g.d.Queries().GcDatabaseBytes(ctx)
	if err != nil {
		return diskFigures{}
	}
	return diskFigures{volume: int64(usage.TotalBytes - usage.FreeBytes), database: database, ok: true}
}

// diskReport is the disk section of a receipt. Nil when the figures could
// not be read (as the Java service answered when its compaction failed).
func (g *GC) diskReport(ctx context.Context, before diskFigures) *diskReport {
	after := g.diskNow(ctx)
	if !before.ok || !after.ok {
		return nil
	}
	return &diskReport{
		State:                 "COMPACTED",
		BlobTablesBytesBefore: before.volume, BlobTablesBytesAfter: after.volume,
		DatabaseBytesBefore: before.database, DatabaseBytesAfter: after.database,
	}
}
