// Package gc is the garbage collection: plan and sweep under
// /artifacts/api/gc (java-surface.md, Parts 16 and 17).
//
//	GET, POST /artifacts/api/gc/plan           what a sweep run now would do; changes nothing
//	GET, POST /artifacts/api/gc/repositories   the same plan, one line per repository
//	POST      /artifacts/api/gc/sweep          the sweep
//
// A POST may carry the pins of the platform ({"pins":{...}}, what
// qits-orchestrator sends); without them the service reads four pin
// sources itself: qits-deployments, qits-maintenance, qits-workspaces and
// qits-projects. Nobody then names the images in use on the nodes, so such a
// plan is never executable and such a sweep deletes nothing (qits-6007). Only the
// request can bring the sixth pin, the git host's test baselines (qits-5380);
// without it ci-baselines keeps everything. A pin
// source that does not answer is never an HTTP error: the plan says executable:false and the sweep says "aborted", both with 200.
//
// The parts:
//
//	settings    the configuration
//	pins        the pins of a run, supplied or read over HTTP
//	engine      the one retention rule, and the seam of a repository type
//	<type>gc    one adapter per type on the engine, with its keep closure
//	this        the planner, the sweep, the orphan sweep, the reports, the routes
//
// A sweep deletes files and their rows together, through the families' Go
// APIs, and never by walking the database alone. One sweep runs at a time
// (app.Lock).
package gc

import (
	"context"
	"errors"
	"net/http"
	"sync"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/apigen"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/pins"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/settings"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-integrations-golib/apicall"
)

// GC is the garbage collection of one service instance.
type GC struct {
	d *app.Deps

	mu       sync.Mutex
	settings settings.Settings
	// invalid is why the settings could not be read; the start then fails.
	invalid error

	// build makes the strategies of one run. read reads the pins of one run.
	// Both are fields so that a test can put its own in.
	build func(d *app.Deps, s settings.Settings) []strategy
	read  func(ctx context.Context, s settings.Settings, supplied *pins.Supplied) *pins.Pins
}

// instances holds one GC per service instance (*app.Deps -> *GC).
var instances sync.Map

// For returns the GC of a service instance. The first call builds it with
// the settings of the environment.
func For(d *app.Deps) *GC {
	if g, ok := instances.Load(d); ok {
		return g.(*GC)
	}
	s, err := settings.FromEnv(d.Config.Domain, d.Config.GoModulePrefix())
	g := &GC{d: d, settings: s, invalid: err, build: strategiesOf}
	g.read = func(ctx context.Context, s settings.Settings, supplied *pins.Supplied) *pins.Pins {
		return pins.NewReader(d, s).Read(ctx, supplied)
	}
	actual, _ := instances.LoadOrStore(d, g)
	return actual.(*GC)
}

// Configure changes the settings of this instance. For tests and for the
// set-up of a contract state.
func (g *GC) Configure(change func(*settings.Settings)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	change(&g.settings)
	g.invalid = nil
}

func (g *GC) current() settings.Settings {
	g.mu.Lock()
	defer g.mu.Unlock()
	s := g.settings
	// A run must not see a later change of the map.
	s.Types = make(map[string]settings.TypeEntry, len(g.settings.Types))
	for wire, entry := range g.settings.Types {
		s.Types[wire] = entry
	}
	return s
}

// Family is this package's entry in internal/families. The Java service
// leaves GET /gc/repositories out of its API document. A setting that
// cannot be read stops the start.
func Family() app.Family {
	return app.Family{
		Name: "gc", Register: Register, Hidden: []string{"GET /artifacts/api/gc/repositories"},
		Start: func(_ context.Context, d *app.Deps) error {
			g := For(d)
			g.mu.Lock()
			defer g.mu.Unlock()
			return g.invalid
		},
	}
}

// FamilyWith is Family with the given settings in place of the environment's.
func FamilyWith(s settings.Settings) app.Family {
	f := Family()
	set := func(d *app.Deps) { For(d).Configure(func(current *settings.Settings) { *current = s }) }
	f.Start = func(_ context.Context, d *app.Deps) error { set(d); return nil }
	f.Register = func(mux app.Mux, d *app.Deps) { set(d); Register(mux, d) }
	return f
}

// Register registers the routes. Who may call (GcPlanController): a read of
// the plan is open to every reader role; a plan with supplied pins needs
// admin, admin-agent (qits-5558) or system; the sweep needs system.
func Register(mux app.Mux, d *app.Deps) {
	g := For(d)
	gate := apicall.Roles(d.Roles, map[apicall.Operation][]string{
		apigen.OpGetGcPlan:                          app.ReadRoles,
		apigen.OpPlanGcWithSuppliedPins:             {app.RoleAdmin, app.RoleAdminAgent, app.RoleSystem},
		apigen.OpPlanGcRepositoriesWithSuppliedPins: {app.RoleAdmin, app.RoleAdminAgent, app.RoleSystem},
		apigen.OpSweepGc:                            {app.RoleSystem},
	})
	apigen.RegisterGcPlanController(mux, g, gate, d.Failed, apicall.Options{NoNewline: true, ContentLength: true})
	mux.Handle("GET /artifacts/api/gc/repositories", d.Read(http.HandlerFunc(g.serveRepositories)))
}

// maxBody is the largest request body. The baselines are the largest pin
// document, about 1 MB.
const maxBody = 32 << 20

// supplied reads the optional pins of a POST. An error is the 400: a caller
// that meant to supply pins and mistyped them must not get a run that read
// other ones.
func supplied(body *apigen.GcSuppliedPins, err error) (*pins.Supplied, error) {
	if err == nil && body == nil {
		return nil, nil
	}
	if err == nil {
		var s *pins.Supplied
		if s, err = pins.ParseSupplied(*body); err == nil {
			return s, nil
		}
	}
	return nil, errors.New(
		`the gc request body must be {"pins":{"deployments":…,"dependencies":…,"workspaceLaunches":…,"projectLaunches":…,"runnerImages":…}} or absent: ` + err.Error())
}

func (g *GC) GetGcPlan(ctx context.Context, _ apigen.GetGcPlanCall) (none apigen.GetGcPlanAnswer, _ error) {
	report, err := g.newRun().plan(ctx, nil)
	if err != nil {
		return none, &app.Failure{What: "gc plan", Err: err}
	}
	return apigen.GetGcPlan200(planReportOf(report)), nil
}

func (g *GC) PlanGcWithSuppliedPins(ctx context.Context, call apigen.PlanGcWithSuppliedPinsCall) (none apigen.PlanGcWithSuppliedPinsAnswer, _ error) {
	pins, err := supplied(call.Body(maxBody))
	if err != nil {
		return apigen.PlanGcWithSuppliedPins400(apigen.Message{Message: err.Error()}), nil
	}
	report, err := g.newRun().plan(ctx, pins)
	if err != nil {
		return none, &app.Failure{What: "gc plan", Err: err}
	}
	return apigen.PlanGcWithSuppliedPins200(planReportOf(report)), nil
}

func (g *GC) PlanGcRepositoriesWithSuppliedPins(ctx context.Context, call apigen.PlanGcRepositoriesWithSuppliedPinsCall) (none apigen.PlanGcRepositoriesWithSuppliedPinsAnswer, _ error) {
	pins, err := supplied(call.Body(maxBody))
	if err != nil {
		return apigen.PlanGcRepositoriesWithSuppliedPins400(apigen.Message{Message: err.Error()}), nil
	}
	report, err := g.newRun().plan(ctx, pins)
	if err != nil {
		return none, &app.Failure{What: "gc plan", Err: err}
	}
	return apigen.PlanGcRepositoriesWithSuppliedPins200(repositoriesReportOf(perRepository(report))), nil
}

func perRepository(report planReport) repositoriesReport {
	return repositoriesReport{
		GeneratedAt: report.GeneratedAt, Executable: report.Executable, PinFailures: report.PinFailures,
		GraceWindow: report.GraceWindow, Repositories: report.Repositories,
	}
}

// serveRepositories is GET /gc/repositories, which the API document leaves out.
func (g *GC) serveRepositories(w http.ResponseWriter, r *http.Request) {
	report, err := g.newRun().plan(r.Context(), nil)
	if err != nil {
		g.d.Fail(w, r, "gc plan", err)
		return
	}
	httpkit.JSON(w, http.StatusOK, repositoriesReportOf(perRepository(report)))
}

func (g *GC) SweepGc(ctx context.Context, call apigen.SweepGcCall) (none apigen.SweepGcAnswer, _ error) {
	pins, err := supplied(call.Body(maxBody))
	if err != nil {
		return apigen.SweepGc400(apigen.Message{Message: err.Error()}), nil
	}
	// The sweep runs to its end when the caller hangs up: a sweep cut in
	// the middle of a delete is what leaves work half done.
	report, err := g.newRun().sweep(context.WithoutCancel(ctx), pins)
	if err != nil {
		return none, &app.Failure{What: "gc sweep", Err: err}
	}
	return apigen.SweepGc200(sweepReportOf(report)), nil
}
