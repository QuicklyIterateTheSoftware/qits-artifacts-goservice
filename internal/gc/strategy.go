package gc

import (
	"context"
	"errors"
	"sort"
	"strconv"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/pins"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/settings"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
)

// strategy is one type's policy in a run (GcStrategy). A type has exactly
// one; two for one type is reported as a fault and neither runs.
type strategy interface {
	// name is the Java class name. It is on the wire.
	name() string
	typ() repositories.Type
	// readsPins: the strategy must not plan while a pin source is unanswered.
	readsPins() bool
	// note is a caption for the report; "" when there is none.
	note() string
	// plan decides what would be deleted. It changes nothing.
	plan(ctx context.Context, p *pins.Pins) (engine.Plan, error)
	// apply deletes the dead identities of a plan, rows and files together.
	apply(ctx context.Context, plan engine.Plan, grace engine.Grace) (engine.Applied, error)
}

// illegalState is a refusal that the Java service threw as an
// IllegalStateException. The reports print the class name before the
// message, and readers know these lines.
type illegalState struct{ msg string }

func (e illegalState) Error() string { return e.msg }

// message is how a refusal reads in a report: "<ExceptionSimpleName>:
// <message>" for a ported Java refusal, "error: <message>" for a Go error.
func message(err error) string {
	var refused illegalState
	if errors.As(err, &refused) {
		return "IllegalStateException: " + refused.msg
	}
	return "error: " + err.Error()
}

// own binds a type's adapter to the one engine (OwnGcStrategy).
type own struct {
	adapter   engine.Adapter
	className string
	caption   string
	settings  settings.Settings
	now       func() time.Time
}

func (o own) name() string           { return o.className }
func (o own) typ() repositories.Type { return o.adapter.Type() }
func (o own) readsPins() bool        { return true }
func (o own) note() string           { return o.caption }

func (o own) plan(ctx context.Context, p *pins.Pins) (engine.Plan, error) {
	plan, _, err := o.planWith(ctx, p, nil)
	return plan, err
}

// planWith is plan over this store and, with foreign set, the identities of
// the old store too (keeps.go). It also returns the local candidates.
func (o own) planWith(ctx context.Context, p *pins.Pins, foreign *engine.Foreign) (engine.Plan, []engine.Candidate, error) {
	wire := o.adapter.Type().Wire()
	if !p.Complete() {
		return engine.Plan{}, nil, illegalState{"refusing to plan " + wire + " without live pins: " + p.WhyIncomplete()}
	}
	entry, err := o.settings.Of(wire)
	if err != nil {
		return engine.Plan{}, nil, illegalState{err.Error()}
	}
	if entry.Strategy != settings.Own {
		return engine.Plan{}, nil, illegalState{wire + " is configured as '" + string(entry.Strategy) + "' but this strategy only runs the own engine; set qits.artifacts.gc.type." + wire + ".strategy=own or retire this bean"}
	}
	local, err := o.adapter.Enumerate(ctx)
	if err != nil {
		return engine.Plan{}, nil, err
	}
	window, err := o.settings.RequireWindow(wire)
	if err != nil {
		return engine.Plan{}, nil, illegalState{err.Error()}
	}
	candidates := local
	if foreign != nil {
		candidates = engine.Union(local, foreign)
		if migrating, ok := o.adapter.(engine.Migrating); ok {
			migrating.Migrate(foreign)
		}
	}
	now := o.now()
	pinned, err := o.adapter.PinnedBy(ctx, candidates, p)
	if err != nil {
		return engine.Plan{}, nil, err
	}
	var held map[string]struct{}
	if holder, ok := o.adapter.(engine.Holder); ok {
		if held, err = holder.Held(ctx); err != nil {
			return engine.Plan{}, nil, err
		}
	}
	plan := engine.OwnPlan(o.adapter.Less, candidates, window, now, engine.Keeps(pinned, p), held)
	if warner, ok := o.adapter.(engine.Warner); ok {
		plan.Warnings = warner.Warnings()
	}
	if prober, ok := o.adapter.(engine.Prober); ok && foreign == nil {
		// Not in a run of the migration: a probe would copy the dead in.
		plan.Warnings = append(plan.Warnings, prober.Probe(ctx, plan.Dead)...)
	}
	return plan, local, nil
}

func (o own) apply(ctx context.Context, plan engine.Plan, grace engine.Grace) (engine.Applied, error) {
	return o.adapter.Delete(ctx, plan, grace)
}

// The three CI types never delete. They are configured "excluded"; each has
// a strategy so that its report line says a decision was taken.

const (
	baselinesNote   = "permanent: every released tag of the consumer names its baselines by SHA-256, so no record of this type is ever collected and every blob it names is kept."
	screenshotsNote = "stub: the golden-diff loop has never produced a screenshot. The intended rule is branch-scoped — keep the newest record per (git.branch.name, qits.userflow.name) while the branch exists, delete records of deleted branches — and it is implemented when rows exist to plan over, not before."
	videosNote      = "stub: the golden-diff loop has never produced a video. The intended rule is byte-budgeted — keep the newest N per userflow, with N sized in bytes rather than record count, because one video outweighs a branch of screenshots — and it is implemented when rows exist to plan over, not before."
)

// keepAll is the strategy of a CI type. With refuseRows set it refuses to
// plan once the type holds a record: the type then counts as "did not plan",
// which keeps everything too, and the report says that a rule is missing.
type keepAll struct {
	d          *app.Deps
	t          repositories.Type
	className  string
	caption    string
	refuseRows string // the tail of the refusal; "" never refuses
}

func (k keepAll) name() string           { return k.className }
func (k keepAll) typ() repositories.Type { return k.t }
func (k keepAll) readsPins() bool        { return false }
func (k keepAll) note() string           { return k.caption }

func (k keepAll) plan(ctx context.Context, _ *pins.Pins) (engine.Plan, error) {
	if k.refuseRows == "" {
		return engine.NothingDies(), nil
	}
	names, err := repositoriesOf(ctx, k.d, k.t)
	if err != nil {
		return engine.Plan{}, err
	}
	var rows int64
	for _, name := range names {
		n, _, err := blobs.Count(ctx, k.d.DB, name)
		if err != nil {
			return engine.Plan{}, err
		}
		rows += n
	}
	if rows > 0 {
		return engine.Plan{}, illegalState{k.t.Wire() + " holds " + strconv.FormatInt(rows, 10) + " record rows now, and this strategy is a stub — refusing to plan them. " + k.refuseRows}
	}
	return engine.NothingDies(), nil
}

func (k keepAll) apply(_ context.Context, plan engine.Plan, _ engine.Grace) (engine.Applied, error) {
	if len(plan.Dead) > 0 {
		return engine.Applied{}, illegalState{k.className + " condemned " + strconv.Itoa(len(plan.Dead)) + " identities but does not implement apply(); a strategy that can kill must own its deletion mechanics"}
	}
	return engine.Applied{}, nil
}

func ciStrategies(d *app.Deps) []strategy {
	return []strategy{
		keepAll{d: d, t: repositories.CIBaselines, className: "CiBaselinesGcStrategy", caption: baselinesNote},
		keepAll{d: d, t: repositories.CIScreenshots, className: "CiScreenshotsGcStrategy", caption: screenshotsNote,
			refuseRows: "Implement the branch-scoped rule (keep the newest record per (git.branch.name, qits.userflow.name) while the branch exists) before this type is collected."},
		keepAll{d: d, t: repositories.CIVideos, className: "CiVideosGcStrategy", caption: videosNote,
			refuseRows: "Implement the byte-budgeted rule (keep the newest N per userflow, N sized in bytes) before this type is collected."},
	}
}

// repositoriesOf lists the names of the repositories of one type, sorted.
func repositoriesOf(ctx context.Context, d *app.Deps, t repositories.Type) ([]string, error) {
	rows, err := d.Queries().ListRepositories(ctx)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, row := range rows {
		if row.Type == t.Key {
			names = append(names, row.Name)
		}
	}
	sort.Strings(names)
	return names, nil
}

// registeredTypes are the ten repository types in the order of every report
// and of a sweep: the sorted stored keys. Two effects depend on it: SBOMS is
// planned last, after every artifact type deleted its identities, so the
// document of an artifact that died in this run loses its keep in the same
// run; and the Maven and npm closures read SBOMs before SBOMS deletes any.
func registeredTypes() []repositories.Type {
	types := append([]repositories.Type{}, repositories.Types...)
	sort.Slice(types, func(i, j int) bool { return types[i].Key < types[j].Key })
	return types
}

// typeOutcome is what one type did in a plan (GcPlanner.Outcome).
type typeOutcome struct {
	strategy, note, err *string
	plan                *engine.Plan
	st                  strategy
}

const collision = "two strategies claim this type; a type has exactly one policy, and merging them is never the answer"

// claimants groups the strategies by type key.
func claimants(strategies []strategy) map[string][]strategy {
	by := map[string][]strategy{}
	for _, s := range strategies {
		by[s.typ().Key] = append(by[s.typ().Key], s)
	}
	return by
}

func names(claiming []strategy) string {
	all := make([]string, 0, len(claiming))
	for _, s := range claiming {
		all = append(all, s.name())
	}
	sort.Strings(all)
	out := all[0]
	for _, n := range all[1:] {
		out += ", " + n
	}
	return out
}

// noteOf is GcRules.note: an excluded type says so before its strategy's
// own note.
func noteOf(s settings.Settings, wire, strategyNote string) *string {
	entry, err := s.Of(wire)
	if err != nil || entry.Strategy != settings.Excluded {
		return optional(strategyNote)
	}
	if strategyNote == "" {
		return text("excluded by configuration: no engine is configured for this type, so nothing of it is ever deleted — a decision, not a gap.")
	}
	return text(excludedNote + strategyNote)
}

// configurationOf is GcRules.echo: the configured policy of every type.
func configurationOf(s settings.Settings, types []repositories.Type) []typeConfiguration {
	lines := make([]typeConfiguration, 0, len(types))
	for _, t := range types {
		wire := t.Wire()
		entry, err := s.Of(wire)
		if err != nil {
			lines = append(lines, typeConfiguration{Type: wire, Rule: err.Error()})
			continue
		}
		if entry.Strategy == settings.Excluded {
			lines = append(lines, typeConfiguration{Type: wire, Strategy: text("excluded"), Rule: excludedRule})
			continue
		}
		window, err := s.RequireWindow(wire)
		if err != nil {
			lines = append(lines, typeConfiguration{Type: wire, Strategy: text(string(entry.Strategy)), Rule: err.Error()})
			continue
		}
		lines = append(lines, typeConfiguration{Type: wire, Strategy: text(string(entry.Strategy)), Window: text(settings.ISO(window)), Rule: engine.Rule(window)})
	}
	return lines
}
