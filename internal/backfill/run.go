package backfill

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/pins"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

const (
	// LockName is the advisory lock of a run (app.Lock): one process works
	// on it. The contract states hold it to keep a run still.
	LockName = "backfill:run"
	// parallel is how many items one process copies at once.
	parallel = 4
	// maxAttempts is how often a pass tries a failed item, over all passes
	// of one start. POST resets the count.
	maxAttempts = 3
	// maxPasses ends a run that still finds new work after this many
	// passes; it is then stopped with a note, and POST continues it.
	maxPasses = 8
	// RuleClosure is the rule of an item the keep closure had to read.
	RuleClosure = "read by the GC's keep closure of a kept identity"
	// RuleKeepsAll is the rule of a CI blob: the CI types keep everything.
	RuleKeepsAll = "a CI type keeps every blob"
)

// worker runs the backfill of one service instance.
type worker struct {
	d    *app.Deps
	kick chan struct{}
	// now is the clock; a test sets it.
	now func() time.Time
}

func (w *worker) stamp() pgtype.Timestamptz {
	return pgtype.Timestamptz{Time: w.now().UTC(), Valid: true}
}

// poke asks the loop to look for work now.
func (w *worker) poke() {
	select {
	case w.kick <- struct{}{}:
	default:
	}
}

// loop works on the running run until ctx ends: at once, when poked, and
// every interval (so a run the other process left is taken over).
func (w *worker) loop(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		w.work(ctx)
		select {
		case <-ctx.Done():
			return
		case <-w.kick:
		case <-ticker.C:
		}
	}
}

// work continues the running run, if there is one and no other process
// works on it.
func (w *worker) work(ctx context.Context) {
	q := w.d.Queries()
	run, err := q.BackfillRunningRun(ctx)
	if errors.Is(err, pgx.ErrNoRows) || ctx.Err() != nil {
		return
	}
	if err != nil {
		w.d.Log.Warn("backfill: reading the running run", "error", err)
		return
	}
	pool, ok := w.d.DB.(app.Acquirer)
	if !ok {
		w.d.Log.Error("backfill: the database cannot hand out a connection for the run lock")
		return
	}
	release, got, err := app.Lock(ctx, pool, LockName)
	if err != nil || !got {
		return
	}
	defer release()
	// Read it again under the lock: the other process may have ended it.
	if run, err = q.BackfillRunningRun(ctx); err != nil {
		return
	}
	w.run(ctx, run)
}

// run makes passes until a pass copies nothing new. A cancelled ctx (the
// process stops) leaves the run "running": the next process continues it.
func (w *worker) run(ctx context.Context, run store.BackfillRun) {
	q := w.d.Queries()
	finish := func(state, note string) {
		params := store.BackfillFinishRunParams{ID: run.ID, State: state, Note: note, UpdatedAt: w.stamp()}
		if state == "done" {
			params.FinishedAt = params.UpdatedAt
		}
		if err := q.BackfillFinishRun(context.WithoutCancel(ctx), params); err != nil {
			w.d.Log.Error("backfill: ending the run", "run", run.ID, "error", err)
		}
	}
	if !w.d.Upstream.Enabled() {
		finish("stopped", upstreamOff)
		return
	}
	for pass := 1; ; pass++ {
		result, err := w.pass(ctx, run)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			finish("stopped", err.Error())
			return
		}
		if err := q.BackfillNotePass(ctx, store.BackfillNotePassParams{ID: run.ID, Note: result.note(), UpdatedAt: w.stamp()}); err != nil {
			return
		}
		if result.newWork == 0 {
			switch {
			case len(result.unjudged) > 0:
				finish("stopped", result.note())
			case result.failed > 0:
				finish("stopped", result.note())
			default:
				finish("done", "")
			}
			return
		}
		if pass == maxPasses {
			finish("stopped", "the run still found new work after "+itoa(maxPasses)+" passes; POST continues it. "+result.note())
			return
		}
	}
}

// passResult is what one pass did.
type passResult struct {
	// newWork counts items that were copied or found new in the pass.
	newWork int64
	// failed counts the failed items after the pass.
	failed int64
	// unjudged has one sentence per type or list that could not be judged.
	unjudged []string
}

func (r passResult) note() string {
	parts := append([]string{}, r.unjudged...)
	if r.failed > 0 {
		parts = append(parts, itoa(int(r.failed))+" items failed; GET /artifacts/api/migration/backfill lists them")
	}
	return strings.Join(parts, "; ")
}

// pass reads the pins and the old store, asks the GC what it keeps, records
// what must be here, and copies it. An error stops the run.
func (w *worker) pass(ctx context.Context, run store.BackfillRun) (passResult, error) {
	var result passResult
	g := gc.For(w.d)
	supplied, err := pins.ParseSupplied(run.Pins)
	if err != nil {
		return result, errors.New("the stored pins do not parse: " + err.Error())
	}
	p := g.ReadPins(ctx, supplied)
	if !p.Complete() {
		return result, errors.New("the pins are incomplete, so nothing can be judged: " + p.WhyIncomplete())
	}
	inv, err := readInventory(ctx, w.d, p, g.GoModulePrefix())
	if err != nil {
		return result, err
	}
	result.unjudged = append(result.unjudged, inv.failures...)

	var newWork atomic.Int64
	copyOne := func(ctx context.Context, item store.BackfillItem) error {
		cp := inv.copy[item.Type]
		if cp == nil {
			return nil // the type was not listed in this pass; the item waits
		}
		copied, bytes, err := cp(ctx, engine.Key{Repository: item.Repository, Identity: item.Identity})
		if ctx.Err() != nil {
			return ctx.Err()
		}
		state, message := "present", ""
		switch {
		case err != nil:
			state, message = "failed", err.Error()
		case copied:
			state = "copied"
			newWork.Add(1)
		}
		return w.d.Queries().BackfillSetItem(ctx, store.BackfillSetItemParams{
			RunID: run.ID, Type: item.Type, Repository: item.Repository, Identity: item.Identity,
			State: state, Bytes: bytes, Error: message, UpdatedAt: w.stamp(),
		})
	}
	add := func(ctx context.Context, typeKey string, key engine.Key, rule string) error {
		return w.d.Queries().BackfillAddItem(ctx, store.BackfillAddItemParams{
			RunID: run.ID, Type: typeKey, Repository: key.Repository, Identity: key.Identity, Rule: rule, UpdatedAt: w.stamp(),
		})
	}

	// The keep closure reads documents of identities that are only there:
	// they are copied first, and recorded as items.
	for typeKey, f := range inv.foreign {
		typeKey := typeKey
		f.Fetch = func(ctx context.Context, key engine.Key) error {
			if err := add(ctx, typeKey, key, RuleClosure); err != nil {
				return err
			}
			item := store.BackfillItem{Type: typeKey, Repository: key.Repository, Identity: key.Identity}
			if err := copyOne(ctx, item); err != nil {
				return err
			}
			got, err := w.item(ctx, run.ID, item)
			if err != nil {
				return err
			}
			if got.State == "failed" {
				return errors.New(got.Error)
			}
			return nil
		}
	}
	keeps, err := g.Keeps(ctx, p, inv.foreign)
	if err != nil {
		return result, err
	}
	if len(keeps.PinFailures) > 0 {
		return result, errors.New("the pins are incomplete: " + strings.Join(keeps.PinFailures, "; "))
	}
	before, err := w.itemCount(ctx, run.ID)
	if err != nil {
		return result, err
	}
	for _, line := range keeps.Types {
		key := line.Type.Key
		switch {
		case line.Error != "":
			result.unjudged = append(result.unjudged, line.Type.Wire()+" could not be judged: "+line.Error)
		case line.KeepsAll:
			for repo, ids := range inv.ciBlobs[key] {
				for _, id := range ids {
					if err := add(ctx, key, engine.Key{Repository: repo, Identity: id}, RuleKeepsAll); err != nil {
						return result, err
					}
				}
			}
		default:
			f := inv.foreign[key]
			for _, kept := range line.Kept {
				k := engine.Key{Repository: kept.Repository, Identity: kept.Identity}
				if f.Holds(k) {
					if err := add(ctx, key, k, kept.Rule); err != nil {
						return result, err
					}
				}
			}
		}
	}
	after, err := w.itemCount(ctx, run.ID)
	if err != nil {
		return result, err
	}
	newWork.Add(after - before)

	if err := importRecords(ctx, w.d, inv); err != nil {
		result.unjudged = append(result.unjudged, err.Error())
	}
	todo, err := w.d.Queries().BackfillItemsToCopy(ctx, store.BackfillItemsToCopyParams{RunID: run.ID, Attempts: maxAttempts})
	if err != nil {
		return result, err
	}
	if err := each(ctx, todo, func(ctx context.Context, item store.BackfillItem) error { return copyOne(ctx, item) }); err != nil {
		return result, err
	}
	result.newWork = newWork.Load()
	totals, err := w.d.Queries().BackfillTotals(ctx, run.ID)
	if err != nil {
		return result, err
	}
	for _, t := range totals {
		if t.State == "failed" {
			result.failed += t.Items
		}
	}
	return result, nil
}

// each runs fn for every item, parallel at once. The first error that is
// not an item's own (the database, a cancel) stops it.
func each(ctx context.Context, items []store.BackfillItem, fn func(ctx context.Context, item store.BackfillItem) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		wg    sync.WaitGroup
		once  sync.Once
		first error
		slots = make(chan struct{}, parallel)
	)
	for _, item := range items {
		if ctx.Err() != nil {
			break
		}
		slots <- struct{}{}
		wg.Add(1)
		go func(item store.BackfillItem) {
			defer wg.Done()
			defer func() { <-slots }()
			if err := fn(ctx, item); err != nil {
				once.Do(func() { first = err; cancel() })
			}
		}(item)
	}
	wg.Wait()
	return first
}

func (w *worker) item(ctx context.Context, run int64, key store.BackfillItem) (store.BackfillItem, error) {
	return w.d.Queries().BackfillGetItem(ctx, store.BackfillGetItemParams{RunID: run, Type: key.Type, Repository: key.Repository, Identity: key.Identity})
}

func (w *worker) itemCount(ctx context.Context, run int64) (int64, error) {
	return w.d.Queries().BackfillCountItems(ctx, run)
}

func itoa(n int) string { return strconv.Itoa(n) }
