package gc

import (
	"context"
	"sort"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/pins"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/settings"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
)

// run is one plan or one sweep: its settings, its strategies (built once,
// they may remember what they read) and its clock.
type run struct {
	g          *GC
	settings   settings.Settings
	strategies []strategy
	now        time.Time
}

func (g *GC) newRun() *run {
	s := g.current()
	return &run{g: g, settings: s, strategies: g.build(g.d, s), now: g.d.Clock().UTC()}
}

// blockers are the reasons a sweep run now would delete nothing: one
// sentence per pin source that did not answer.
func (r *run) blockers(p *pins.Pins) []string {
	return append([]string{}, p.Failures...)
}

// outcomeOf plans one type (GcPlanner.outcomeOf). It never fails: a type
// that cannot plan is reported with the reason, and keeps everything.
func (r *run) outcomeOf(ctx context.Context, t repositories.Type, claiming []strategy, p *pins.Pins) typeOutcome {
	wire := t.Wire()
	if len(claiming) == 0 {
		return typeOutcome{note: text("no strategy registered for " + wire)}
	}
	if len(claiming) > 1 {
		return typeOutcome{strategy: text(names(claiming)), err: text(collision)}
	}
	st := claiming[0]
	name := text(st.name())
	if st.readsPins() && !p.Complete() {
		return typeOutcome{strategy: name, err: text("live pins unavailable — " + p.WhyIncomplete()), st: st}
	}
	plan, err := st.plan(ctx, p)
	if err != nil {
		return typeOutcome{strategy: name, err: text(message(err)), st: st}
	}
	return typeOutcome{strategy: name, note: noteOf(r.settings, wire, st.note()), plan: &plan, st: st}
}

// plan computes what a sweep run now would do (GcPlanner.plan). It changes
// nothing. A pin source that did not answer is never an error: the plan
// then says executable:false.
func (r *run) plan(ctx context.Context, supplied *pins.Supplied) (planReport, error) {
	p := r.g.read(ctx, r.settings, supplied)
	grace := engine.GraceAt(r.now, r.settings.Grace)
	graceWindow := settings.ISO(r.settings.Grace)
	types := registeredTypes()
	claiming := claimants(r.strategies)

	outcomes := map[string]typeOutcome{}
	typePlans := make([]typePlan, 0, len(types))
	sweep := sweepPlan{BlobIDs: []string{}}
	var warnings []engine.Warning
	for _, t := range types {
		out := r.outcomeOf(ctx, t, claiming[t.Key], p)
		outcomes[t.Key] = out
		line := typePlan{Type: t.Wire(), Strategy: out.strategy, Note: out.note, Error: out.err, Dead: []engine.Identity{}, Kept: []engine.Identity{}}
		if out.plan != nil {
			for _, dead := range out.plan.Dead {
				line.Dead = append(line.Dead, dead.Identity)
			}
			line.Kept = out.plan.Kept
			short := t.Key == repositories.CIBaselines.Key
			if short {
				line.DeadCount, line.KeptCount = number(len(line.Dead)), number(len(line.Kept))
				line.Dead, line.Kept = firstOf(line.Dead), firstOf(line.Kept)
			}
			warnings = append(warnings, out.plan.Warnings...)
			// The type's own figure: the grace window not applied.
			structural := out.plan.Figures("", nil)
			line.BlobsReleased = structural.Released
			line.BlobsSweepable = len(structural.Sweepable)
			line.ReclaimableBytes = engine.Bytes(structural.Sweepable)
			// What a run now would do: the grace window applied.
			matured := out.plan.Figures("", &grace)
			sweep.BlobCount += len(matured.Sweepable)
			sweep.ReclaimableBytes += engine.Bytes(matured.Sweepable)
			sweep.WithheldByGraceWindow += len(matured.Withheld)
			sweep.WithheldBytes += engine.Bytes(matured.Withheld)
			if !short {
				for _, b := range matured.Sweepable {
					sweep.BlobIDs = append(sweep.BlobIDs, b.ID)
				}
			}
		}
		typePlans = append(typePlans, line)
	}
	sort.Strings(sweep.BlobIDs)

	// The files with no row count too: a sweep removes them.
	found := r.g.orphans(ctx, grace, false)
	sweep.BlobCount += found.Removed
	sweep.ReclaimableBytes += found.RemovedBytes
	sweep.WithheldByGraceWindow += found.WithheldByGraceWindow
	sweep.WithheldBytes += found.WithheldBytes

	perRepository, err := r.perRepository(ctx, outcomes, grace)
	if err != nil {
		return planReport{}, err
	}
	configuration := configurationOf(r.settings, types)
	blockers := r.blockers(p)
	return planReport{
		Summary:       summarize(configuration, typePlans, sweep, blockers, graceWindow),
		GeneratedAt:   httpkit.Instant(r.now),
		DryRun:        true,
		GraceWindow:   graceWindow,
		Executable:    len(blockers) == 0,
		PinFailures:   blockers,
		Pins:          pinSources(p),
		Configuration: configuration,
		Types:         typePlans,
		Repositories:  perRepository,
		Sweep:         sweep,
		Untouchable:   found.pool(),
		Warnings:      warnings,
	}, nil
}

// perRepository is one line per repository row, by name. The figures are
// not additive: a blob that two repositories both give up counts in neither.
func (r *run) perRepository(ctx context.Context, outcomes map[string]typeOutcome, grace engine.Grace) ([]repositorySummary, error) {
	rows, err := r.g.d.Queries().ListRepositories(ctx)
	if err != nil {
		return nil, err
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Name < rows[j].Name })
	out := make([]repositorySummary, 0, len(rows))
	for _, row := range rows {
		t, ok := repositories.TypeOf(row.Type)
		if !ok || t.Proxy {
			continue
		}
		outcome := outcomes[row.Type]
		line := repositorySummary{Repository: row.Name, Type: t.Wire(), Strategy: outcome.strategy, Note: outcome.note, Error: outcome.err}
		if outcome.plan != nil {
			for _, dead := range outcome.plan.Dead {
				if dead.Repository == row.Name {
					line.IdentitiesCondemned++
				}
			}
			for _, kept := range outcome.plan.Kept {
				if kept.Repository == row.Name {
					line.IdentitiesKept++
				}
			}
			structural := outcome.plan.Figures(row.Name, nil)
			matured := outcome.plan.Figures(row.Name, &grace)
			line.BlobsSweepable = len(structural.Sweepable)
			line.ReclaimableBytes = engine.Bytes(structural.Sweepable)
			line.WithheldByGraceWindow = len(matured.Withheld)
			line.WithheldBytes = engine.Bytes(matured.Withheld)
		}
		out = append(out, line)
	}
	return out, nil
}
