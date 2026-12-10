// Package backfill is the end of the migration from the old Java service
// (qits-3560, owner decision: "A final backfill copies the pinned versions
// nobody read. The Java store is retired only after a check that every pin
// resolves in the new store."). It goes away with internal/upstream.
//
//	POST /artifacts/api/migration/backfill   start a run, or continue the stopped one
//	GET  /artifacts/api/migration/backfill   the progress of the last run, by data
//	GET  /artifacts/api/migration/check      the pin check
//	POST /artifacts/api/migration/check      the same, with the pins in the body
//	POST /artifacts/api/migration/release    the Java service forgets what is whole here (release.go)
//
// Only qits:admin and qits:system may call them. A POST may carry the pins
// as the GC takes them ({"pins":{...}}); without them the run reads the five
// pin sources itself.
//
// What must be here is what the GC would keep, asked of the GC itself
// (gc.Keeps): every pinned identity with its keep closure, and everything
// the GC keeps by rule (the newest two releases of a group, what was read
// inside the type's window, an npm dist-tag, "latest" and the newest calver
// tag of an image, an SBOM whose artifact is here), judged over this store
// and the old store together. The three CI types keep everything, so every
// blob of theirs is copied. After the Java service is switched off nothing
// can be fetched from it, so all of that is copied, not only the pins.
//
// A run lives in the database (backfill_run, backfill_item), not in a
// request: the service works on it in the background, one process at a
// time (app.Lock). When the process stops (SIGTERM, a deploy) the run stays
// "running" and the next process continues it. Every copy goes through the
// families' Copy functions, which do nothing for what is here already.
//
// The check is a read of this store alone: for every identity the GC keeps,
// its rows are here and its files are on the volume with the right size,
// and the digest of every file up to 4 MiB is read again. With the upstream
// on it also lists what is kept but still only in the old store. Switch the
// upstream off (QITS_ARTIFACTS_JAVA_ORIGIN=off) only when it passes.
package backfill

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/pins"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

const (
	backfillPath = "/artifacts/api/migration/backfill"
	checkPath    = "/artifacts/api/migration/check"
	// interval is how often an idle process looks for a run to continue.
	interval = 30 * time.Second
	// maxBody caps the pin documents of a POST.
	maxBody = 32 << 20
	// listed caps the items a report lists by name per state.
	listed = 500
	// upstreamOff is the refusal while no Java service is configured.
	upstreamOff = "the upstream is off (QITS_ARTIFACTS_JAVA_ORIGIN=off): there is no old store to copy from"
)

// workers holds one worker per service instance (*app.Deps -> *worker).
var workers sync.Map

func workerOf(d *app.Deps) *worker {
	if w, ok := workers.Load(d); ok {
		return w.(*worker)
	}
	w, _ := workers.LoadOrStore(d, &worker{d: d, kick: make(chan struct{}, 1), now: d.Clock})
	return w.(*worker)
}

// Family is this package's entry in internal/families.
func Family() app.Family {
	return app.Family{
		Name:     "backfill",
		Register: Register,
		Start: func(ctx context.Context, d *app.Deps) error {
			go workerOf(d).loop(ctx, interval)
			return nil
		},
	}
}

// Register registers the five routes.
func Register(mux app.Mux, d *app.Deps) {
	w := workerOf(d)
	guard := d.Roles(app.RoleAdmin, app.RoleSystem)
	mux.Handle("GET "+backfillPath, guard(http.HandlerFunc(w.serveReport)))
	mux.Handle("POST "+backfillPath, guard(http.HandlerFunc(w.serveStart)))
	mux.Handle("GET "+checkPath, guard(http.HandlerFunc(w.serveCheck)))
	mux.Handle("POST "+checkPath, guard(http.HandlerFunc(w.serveCheck)))
	mux.Handle("POST "+releasePath, guard(http.HandlerFunc(w.serveRelease)))
}

// suppliedPins reads the optional pins of a POST. ok is false when it
// answered 400.
func suppliedPins(w http.ResponseWriter, r *http.Request) (raw []byte, s *pins.Supplied, ok bool) {
	if r.Method != http.MethodPost || r.Body == nil {
		return nil, nil, true
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err == nil {
		if s, err = pins.ParseSupplied(body); err == nil {
			if s == nil {
				return nil, nil, true
			}
			return body, s, true
		}
	}
	httpkit.Message(w, http.StatusBadRequest,
		`the body must be {"pins":{"deployments":…,"ciDaemon":…,"dependencies":…,"workspaceLaunches":…,"projectLaunches":…}} or absent: `+err.Error())
	return nil, nil, false
}

// serveStart starts a run, or continues the one that runs or stopped. It
// answers 202 with the report; the work runs in the background.
func (w *worker) serveStart(rw http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if !w.d.Upstream.Enabled() {
		httpkit.Message(rw, http.StatusConflict, "the backfill did not start: "+upstreamOff)
		return
	}
	raw, _, ok := suppliedPins(rw, r)
	if !ok {
		return
	}
	q := w.d.Queries()
	last, err := q.BackfillLatestRun(ctx)
	switch {
	case err != nil && !errors.Is(err, pgx.ErrNoRows):
		w.d.Fail(rw, "reading the last backfill run", err)
		return
	case err == nil && last.State == "running":
		// It goes on; the pins it started with stay.
	case err == nil && last.State == "stopped":
		if err := q.BackfillRetryFailed(ctx, last.ID); err != nil {
			w.d.Fail(rw, "resuming the backfill", err)
			return
		}
		if err := q.BackfillResumeRun(ctx, store.BackfillResumeRunParams{ID: last.ID, UpdatedAt: w.stamp()}); err != nil {
			w.d.Fail(rw, "resuming the backfill", err)
			return
		}
	default:
		if _, err := q.BackfillStartRun(ctx, store.BackfillStartRunParams{Pins: raw, StartedAt: w.stamp()}); err != nil {
			w.d.Fail(rw, "starting the backfill", err)
			return
		}
	}
	w.poke()
	report, err := w.report(ctx)
	if err != nil {
		w.d.Fail(rw, "reading the backfill", err)
		return
	}
	httpkit.JSON(rw, http.StatusAccepted, report)
}

func (w *worker) serveReport(rw http.ResponseWriter, r *http.Request) {
	report, err := w.report(r.Context())
	if err != nil {
		w.d.Fail(rw, "reading the backfill", err)
		return
	}
	httpkit.JSON(rw, http.StatusOK, report)
}

// Report is the answer of GET .../backfill: the last run and its items,
// counted by data.
type Report struct {
	// Run is the last run; null when none ran.
	Run      *RunJSON `json:"run"`
	Upstream string   `json:"upstream"`
	// Copied: copied by this run. Present: here already. Pending: still
	// only in the old store. Failed: the last try failed.
	Copied  Figure `json:"copied"`
	Present Figure `json:"present"`
	Pending Figure `json:"pending"`
	Failed  Figure `json:"failed"`
	// Types are the same figures per GC type.
	Types []TypeFigures `json:"types"`
	// FailedItems and PendingItems name the items, at most 500 each.
	FailedItems  []ItemJSON `json:"failedItems"`
	PendingItems []ItemJSON `json:"pendingItems"`
}

// RunJSON is one run.
type RunJSON struct {
	ID         int64      `json:"id"`
	State      string     `json:"state"`
	PinsGiven  bool       `json:"pinsSupplied"`
	StartedAt  time.Time  `json:"startedAt"`
	UpdatedAt  time.Time  `json:"updatedAt"`
	FinishedAt *time.Time `json:"finishedAt"`
	Passes     int32      `json:"passes"`
	Note       string     `json:"note"`
}

// Figure is a count of items and their bytes.
type Figure struct {
	Items int64 `json:"items"`
	Bytes int64 `json:"bytes"`
}

// TypeFigures are the figures of one type.
type TypeFigures struct {
	Type    string `json:"type"`
	Copied  Figure `json:"copied"`
	Present Figure `json:"present"`
	Pending Figure `json:"pending"`
	Failed  Figure `json:"failed"`
}

// ItemJSON is one item.
type ItemJSON struct {
	Type       string `json:"type"`
	Repository string `json:"repository"`
	Identity   string `json:"identity"`
	Rule       string `json:"rule"`
	Error      string `json:"error,omitempty"`
	Attempts   int32  `json:"attempts"`
}

func wireType(key string) string {
	for _, t := range typeList {
		if t.Key == key {
			return t.Wire()
		}
	}
	return key
}

func (w *worker) report(ctx context.Context) (Report, error) {
	out := Report{Upstream: "off", Types: []TypeFigures{}, FailedItems: []ItemJSON{}, PendingItems: []ItemJSON{}}
	if w.d.Upstream.Enabled() {
		out.Upstream = "on"
	}
	q := w.d.Queries()
	run, err := q.BackfillLatestRun(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	out.Run = &RunJSON{ID: run.ID, State: run.State, PinsGiven: run.Pins != nil, StartedAt: run.StartedAt.Time, UpdatedAt: run.UpdatedAt.Time, Passes: run.Passes, Note: run.Note}
	if run.FinishedAt.Valid {
		t := run.FinishedAt.Time
		out.Run.FinishedAt = &t
	}
	totals, err := q.BackfillTotals(ctx, run.ID)
	if err != nil {
		return out, err
	}
	byType := map[string]*TypeFigures{}
	for _, t := range totals {
		line := byType[t.Type]
		if line == nil {
			line = &TypeFigures{Type: wireType(t.Type)}
			byType[t.Type] = line
		}
		f := Figure{Items: t.Items, Bytes: t.Bytes}
		var sum, one *Figure
		switch t.State {
		case "copied":
			sum, one = &out.Copied, &line.Copied
		case "present":
			sum, one = &out.Present, &line.Present
		case "pending":
			sum, one = &out.Pending, &line.Pending
		default:
			sum, one = &out.Failed, &line.Failed
		}
		*one = f
		sum.Items += f.Items
		sum.Bytes += f.Bytes
	}
	for _, t := range typeList {
		if line := byType[t.Key]; line != nil {
			out.Types = append(out.Types, *line)
		}
	}
	for _, state := range []string{"failed", "pending"} {
		items, err := q.BackfillItemsIn(ctx, store.BackfillItemsInParams{RunID: run.ID, State: state, Limit: listed})
		if err != nil {
			return out, err
		}
		for _, it := range items {
			j := ItemJSON{Type: wireType(it.Type), Repository: it.Repository, Identity: it.Identity, Rule: it.Rule, Error: it.Error, Attempts: it.Attempts}
			if state == "failed" {
				out.FailedItems = append(out.FailedItems, j)
			} else {
				out.PendingItems = append(out.PendingItems, j)
			}
		}
	}
	return out, nil
}
