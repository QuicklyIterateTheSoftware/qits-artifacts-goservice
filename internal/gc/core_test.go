package gc

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/pins"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/settings"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// suppliedPins is the body qits-orchestrator sends, as the golden masters
// recorded it: no ciDaemon since qits-ci retired.
const suppliedPins = `{"pins":{` +
	`"deployments":{"pins":[{"applicationName":"qits-artifacts","shas":["aaaa","bbbb"]}]},` +
	`"dependencies":{"generatedAt":"2026-09-04T20:00:00Z","repositories":[{"name":"qits-githost-service","status":"OK"}],` +
	`"pins":[{"ecosystem":"maven","name":"eu.wohlben.qits:qits-blobstore","version":"2026.903.85122","repository":"qits-githost-service","manifestPath":"pom.xml"}]},` +
	`"workspaceLaunches":{"generatedAt":"2026-09-05T06:00:00Z","pins":[{"image":"qits/workspace","version":"2026.903.120000","launches":"workspace"}]},` +
	`"projectLaunches":{"generatedAt":"2026-09-05T06:00:00Z","pins":[{"image":"qits/project-agent","version":"2026.903.090000","launches":"agent"}]},` +
	`"runnerImages":{"generatedAt":"2026-12-22T22:00:00Z","pins":[{"image":"qits/qits-system-runner-go","version":"2026.1222.191349","targets":[{"name":"qits-laptop","reason":"PINNED"}]}]}}}`

// unanswered points the four pin sources at an address nothing listens on.
func unanswered(s *settings.Settings) {
	for _, source := range []*settings.PinSource{&s.Deployments, &s.Maintenance, &s.Workspaces, &s.Projects} {
		source.BaseURL = "http://127.0.0.1:1/api"
		source.Timeout = 2 * time.Second
	}
}

// start runs a service with the GC and the seeded repositories. change
// edits the shipped settings; with strategies given, they replace the ten
// real ones.
func start(t *testing.T, opts testkit.Options, change func(*settings.Settings), strategies func(d *app.Deps, s settings.Settings) []strategy, more ...app.Family) (*testkit.Env, *GC) {
	t.Helper()
	s := settings.Defaults(testkit.Domain)
	unanswered(&s)
	if change != nil {
		change(&s)
	}
	opts.Families = append([]app.Family{repositories.Family(), FamilyWith(s)}, more...)
	env := testkit.Start(t, opts)
	g := For(env.Deps)
	if strategies != nil {
		g.build = strategies
	}
	return env, g
}

// fakeStrategy is a strategy a test writes by hand.
type fakeStrategy struct {
	t        repositories.Type
	class    string
	caption  string
	pinned   bool
	planned  engine.Plan
	planErr  error
	applied  engine.Applied
	applyErr error
	calls    *[]string
	// given, when set, gets the plan each apply is given.
	given *[]engine.Plan
}

func (f fakeStrategy) name() string           { return f.class }
func (f fakeStrategy) typ() repositories.Type { return f.t }
func (f fakeStrategy) readsPins() bool        { return f.pinned }
func (f fakeStrategy) note() string           { return f.caption }
func (f fakeStrategy) plan(context.Context, *pins.Pins) (engine.Plan, error) {
	if f.calls != nil {
		*f.calls = append(*f.calls, "plan "+f.t.Wire())
	}
	if f.planned.Retained == nil {
		f.planned.Retained = map[string]struct{}{}
	}
	return f.planned, f.planErr
}
func (f fakeStrategy) apply(_ context.Context, plan engine.Plan, _ engine.Grace) (engine.Applied, error) {
	if f.given != nil {
		*f.given = append(*f.given, plan)
	}
	if f.calls != nil {
		*f.calls = append(*f.calls, "apply "+f.t.Wire())
	}
	return f.applied, f.applyErr
}

func decode[T any](t *testing.T, body string) T {
	t.Helper()
	var v T
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, body)
	}
	return v
}

func post(t *testing.T, env *testkit.Env, path, bearer, body string) string {
	t.Helper()
	res, got := env.Request(t, "POST", path, bearer, body)
	if res.StatusCode != 200 {
		t.Fatalf("POST %s: %d %s", path, res.StatusCode, got)
	}
	return got
}

func str(p *string) string {
	if p == nil {
		return "<null>"
	}
	return *p
}

var wireTypes = []string{"apk-packages", "ci-baselines", "ci-screenshots", "ci-videos", "daemon-binaries", "docs", "go-modules", "maven-packages", "npm-packages", "oci-images", "sboms"}

// GcPlanTest.everyTypeIsClaimed..., aTypeNoStrategyClaimsIsReportedAsSuchRatherThanOmitted,
// twoStrategiesForOneTypeIsAPolicyCollisionAndNeitherRuns,
// aStrategyThatCannotEstablishItsKeepSetAbortsItsTypeAndFreesNothingOfIt.
func TestEveryTypeIsInThePlanWithItsStrategyOrItsReason(t *testing.T) {
	old := time.Now().Add(-48 * time.Hour)
	env, _ := start(t, testkit.Options{}, nil, func(d *app.Deps, s settings.Settings) []strategy {
		return append(ciStrategies(d, s),
			fakeStrategy{t: repositories.DaemonBinaries, class: "DaemonBinariesGcStrategy", pinned: true, planned: engine.Plan{
				Dead: []engine.Dead{{Identity: engine.Identity{Repository: "daemons", Identity: "d@1", Rule: "dead"}, StampedAt: old, Blobs: []engine.Blob{{Key: "a", ID: "aa", Size: 2048, StoredAt: old}}}},
				Kept: []engine.Identity{{Repository: "daemons", Identity: "d@2", Rule: "kept"}},
			}},
			fakeStrategy{t: repositories.Docs, class: "B"}, fakeStrategy{t: repositories.Docs, class: "A"},
			fakeStrategy{t: repositories.GoModules, class: "GoModulesGcStrategy", planErr: illegalState{"cannot say — because"}},
			fakeStrategy{t: repositories.NPMPackages, class: "NpmPackagesGcStrategy", caption: "First sentence. Second sentence.", planErr: errors.New("the database is away")},
		)
	})
	plan := decode[planReport](t, post(t, env, "/artifacts/api/gc/plan", env.Idp.Admin(t), suppliedPins))
	if !plan.Executable || !plan.DryRun || plan.GraceWindow != "PT6H" || len(plan.PinFailures) != 0 || len(plan.Pins) != 5 {
		t.Fatalf("plan head: %+v", plan)
	}
	var got []string
	byType := map[string]typePlan{}
	for _, line := range plan.Types {
		got = append(got, line.Type)
		byType[line.Type] = line
	}
	if strings.Join(got, ",") != strings.Join(wireTypes, ",") || len(plan.Configuration) != 11 {
		t.Fatalf("types: %v", got)
	}
	check := func(wire, strategy, note, problem string) {
		t.Helper()
		line := byType[wire]
		if str(line.Strategy) != strategy || str(line.Note) != note || str(line.Error) != problem {
			t.Errorf("%s: strategy %q note %q error %q", wire, str(line.Strategy), str(line.Note), str(line.Error))
		}
	}
	check("ci-baselines", "CiBaselinesGcStrategy", baselinesNoPinsNote, "<null>")
	check("ci-screenshots", "CiScreenshotsGcStrategy", excludedNote+screenshotsNote, "<null>")
	check("daemon-binaries", "DaemonBinariesGcStrategy", "<null>", "<null>")
	check("docs", "A, B", "<null>", collision)
	check("go-modules", "GoModulesGcStrategy", "<null>", "IllegalStateException: cannot say — because")
	check("npm-packages", "NpmPackagesGcStrategy", "<null>", "error: the database is away")
	check("maven-packages", "<null>", "no strategy registered for maven-packages", "<null>")
	daemons := byType["daemon-binaries"]
	if len(daemons.Dead) != 1 || len(daemons.Kept) != 1 || daemons.BlobsReleased != 1 || daemons.BlobsSweepable != 1 || daemons.ReclaimableBytes != 2048 {
		t.Errorf("daemons figures: %+v", daemons)
	}
	if plan.Sweep.BlobCount != 1 || plan.Sweep.ReclaimableBytes != 2048 || strings.Join(plan.Sweep.BlobIDs, ",") != "aa" {
		t.Errorf("sweep: %+v", plan.Sweep)
	}
	// GcSummary: the headline and one line per type.
	wantHead := "a sweep run now would execute this plan: 1 identities would be deleted and 1 blob files unlinked, reclaiming 2.0 KiB."
	if plan.Summary.Headline != wantHead || !plan.Summary.Executable || plan.Summary.IdentitiesCondemned != 1 || plan.Summary.Reclaimable != "2.0 KiB" {
		t.Errorf("summary: %+v", plan.Summary)
	}
	lines := map[string]string{}
	for i, line := range plan.Summary.Types {
		lines[wireTypes[i]] = line
	}
	for wire, want := range map[string]string{
		"ci-baselines":    "ci-baselines (pinned): 0 identities condemned, 0 kept, 0 blobs freed, 0 B reclaimable — every baseline is kept: the request brought no baseline pins (pins.baselines, the git host's answer).",
		"daemon-binaries": "daemon-binaries (own, P0D): 1 identities condemned, 1 kept, 1 blobs freed, 2.0 KiB reclaimable",
		"docs":            "docs (own, P0D): refused: two strategies claim this type; a type has exactly one policy, and merging them is never the answer",
		"go-modules":      "go-modules (own, P0D): refused: IllegalStateException: cannot say",
		"maven-packages":  "maven-packages (own, P0D): no strategy registered, so nothing of it is ever collected",
	} {
		if lines[wire] != want {
			t.Errorf("summary line:\n got %s\nwant %s", lines[wire], want)
		}
	}
	// GcPlanTest.everyRepositoryGetsALine..., aRepositoryOfARefusedOrExcludedTypeCarriesThatTypesReason...
	repos := map[string]repositorySummary{}
	for _, line := range plan.Repositories {
		repos[line.Repository] = line
	}
	if len(plan.Repositories) != 11 {
		t.Fatalf("repositories: %d", len(plan.Repositories))
	}
	if d := repos["daemons"]; d.IdentitiesCondemned != 1 || d.IdentitiesKept != 1 || d.BlobsSweepable != 1 || d.ReclaimableBytes != 2048 || str(d.Strategy) != "DaemonBinariesGcStrategy" {
		t.Errorf("daemons repository: %+v", d)
	}
	if d := repos["docs"]; str(d.Error) != collision || d.Type != "docs" {
		t.Errorf("docs repository: %+v", d)
	}
	if d := repos["qits"]; d.Type != "oci-images" || str(d.Note) != "no strategy registered for oci-images" {
		t.Errorf("qits repository: %+v", d)
	}
	// The repositories route is the same run, cut down.
	list := decode[repositoriesReport](t, post(t, env, "/artifacts/api/gc/repositories", env.Idp.System(t), suppliedPins))
	if !list.Executable || list.GraceWindow != "PT6H" || len(list.Repositories) != 11 || list.Repositories[0].Repository != "apk" {
		t.Errorf("repositories route: %+v", list)
	}
}

// GcTypeConfigTest.thePlanEchoesEveryTypesStrategyWindowAndEffectiveRule and
// the faults of a configuration.
func TestThePlanEchoesTheConfiguration(t *testing.T) {
	month := 30 * 24 * time.Hour
	env, _ := start(t, testkit.Options{}, func(s *settings.Settings) {
		s.Types["oci-images"] = settings.TypeEntry{Strategy: settings.Own, Window: &month}
		s.Types["docs"] = settings.TypeEntry{Strategy: settings.Own}
		delete(s.Types, "sboms")
	}, func(d *app.Deps, s settings.Settings) []strategy { return ciStrategies(d, s) })
	plan := decode[planReport](t, post(t, env, "/artifacts/api/gc/plan", env.Idp.Admin(t), suppliedPins))
	lines := map[string]typeConfiguration{}
	for _, line := range plan.Configuration {
		lines[line.Type] = line
	}
	check := func(wire, strategy, window, rule string) {
		t.Helper()
		line := lines[wire]
		if str(line.Strategy) != strategy || str(line.Window) != window || line.Rule != rule {
			t.Errorf("%s: %q %q %q", wire, str(line.Strategy), str(line.Window), line.Rule)
		}
	}
	check("ci-videos", "excluded", "<null>", excludedRule)
	check("npm-packages", "own", "P0D", engine.Rule(0))
	check("oci-images", "own", "P30D", engine.Rule(month))
	check("docs", "own", "<null>", "no window configured for docs; set qits.artifacts.gc.type.docs.window to an ISO-8601 duration such as P30D")
	check("sboms", "<null>", "<null>", "no garbage collection policy configured for sboms; set qits.artifacts.gc.type.sboms.strategy (own or excluded)")
}

// fakeAdapter is an adapter with no identity, for the binder's refusals.
type fakeAdapter struct{ t repositories.Type }

func (a fakeAdapter) Type() repositories.Type                               { return a.t }
func (a fakeAdapter) Enumerate(context.Context) ([]engine.Candidate, error) { return nil, nil }
func (a fakeAdapter) PinnedBy(context.Context, []engine.Candidate, *pins.Pins) (engine.Pinned, error) {
	return engine.None, nil
}
func (a fakeAdapter) Less(x, y engine.Candidate) bool { return x.Identity < y.Identity }
func (a fakeAdapter) Delete(context.Context, engine.Plan, engine.Grace) (engine.Applied, error) {
	return engine.Applied{}, nil
}

// OwnGcStrategy: the refusals of the binder, with Java's sentences.
func TestTheOwnBinderRefusesWhatItMustNotPlan(t *testing.T) {
	s := settings.Defaults("example.test")
	s.Types["docs"] = settings.TypeEntry{Strategy: settings.Excluded}
	s.Types["sboms"] = settings.TypeEntry{Strategy: settings.Own}
	delete(s.Types, "npm-packages")
	bind := func(typ repositories.Type) own {
		return own{adapter: fakeAdapter{typ}, className: "X", settings: s, now: time.Now}
	}
	incomplete := pins.None()
	incomplete.Failures = []string{"one", "two"}
	for _, c := range []struct {
		typ  repositories.Type
		pins *pins.Pins
		want string
	}{
		{repositories.MavenPackages, incomplete, "IllegalStateException: refusing to plan maven-packages without live pins: one; two"},
		{repositories.Docs, pins.None(), "IllegalStateException: docs is configured as 'excluded' but this strategy only runs the own engine; set qits.artifacts.gc.type.docs.strategy=own or retire this bean"},
		{repositories.NPMPackages, pins.None(), "IllegalStateException: no garbage collection policy configured for npm-packages; set qits.artifacts.gc.type.npm-packages.strategy (own or excluded)"},
		{repositories.SBOMs, pins.None(), "IllegalStateException: no window configured for sboms; set qits.artifacts.gc.type.sboms.window to an ISO-8601 duration such as P30D"},
	} {
		_, err := bind(c.typ).plan(context.Background(), c.pins)
		if err == nil || message(err) != c.want {
			t.Errorf("%s: %v", c.typ.Wire(), err)
		}
	}
	if _, err := bind(repositories.MavenPackages).plan(context.Background(), pins.None()); err != nil {
		t.Errorf("a configured type plans: %v", err)
	}
}

var volatile = regexp.MustCompile(`"(readAt|executedAt|generatedAt|runId)":"[^"]*"|"tookMillis":\d+`)

// The aborted receipt, letter for letter (GcSweepExecutor.aborted, and the
// golden master a-registry-handed-a-pin-it-cannot-file).
func TestAnAbortedSweepAnswers200WithAZeroSweepSection(t *testing.T) {
	calls := []string{}
	env, _ := start(t, testkit.Options{}, nil, func(d *app.Deps, s settings.Settings) []strategy {
		return []strategy{fakeStrategy{t: repositories.Docs, class: "DocsGcStrategy", calls: &calls}}
	})
	body := post(t, env, "/artifacts/api/gc/sweep", env.Idp.System(t), strings.Replace(suppliedPins, `"ecosystem":"maven"`, `"ecosystem":"cargo"`, 1))
	why := "the run was aborted before anything was deleted: supplied: qits-platform-maintenance dependency pins: IllegalStateException: qits-platform-maintenance returned a pin for an ecosystem this store cannot file: cargo"
	types := ""
	for i, wire := range wireTypes {
		if i > 0 {
			types += ","
		}
		types += `{"type":"` + wire + `","strategy":null,"note":null,"error":"` + why + `","deleted":[],"withheldByGraceWindow":[]}`
	}
	source := func(name, outcome, keeps string) string {
		return `{"source":"supplied: ` + name + `","url":"","answered":true,"outcome":"` + outcome + `",X,X,"pinCount":N,"keeps":[` + keeps + `]}`
	}
	want := `{"X,"dryRun":false,"graceWindow":"PT6H","aborted":"` + why + `","pins":[` +
		source("qits-platform-deployments", "1 application pins over 2 image shas — what is serving, and what a rollback would restore", `"qits-artifacts:aaaa","qits-artifacts:bbbb"`) + "," +
		`{"source":"supplied: qits-platform-maintenance","url":"","answered":false,"outcome":"supplied: qits-platform-maintenance dependency pins: IllegalStateException: qits-platform-maintenance returned a pin for an ecosystem this store cannot file: cargo",X,X,"pinCount":N,"keeps":[]},` +
		source("qits-workspaces", "1 launch images over 1 coordinates — what a workspace or editor start would pull TODAY", `"qits/workspace:2026.903.120000"`) + "," +
		source("qits-projects", "1 launch images over 1 coordinates — what an agent or refinement start would pull TODAY", `"qits/project-agent:2026.903.090000"`) + "," +
		source("qits-system", "1 runner image pins over 1 coordinates (1 target, 0 service) — what a runner is pinned to or runs", `"qits/qits-system-runner-go:2026.1222.191349"`) +
		`],"types":[` + types + `],"sweep":{"blobsUnlinked":0,"bytesReclaimed":0,"withheldByGraceWindow":0,"withheldBytes":0,"stillReferenced":0,"alreadyGone":0,"unlinkedBlobIds":[]},` +
		`"disk":null,"untouchable":{"reason":"not computed: this run aborted before taking a census, and deleted nothing","blobCount":0,"bytes":0,"blobIds":[]},X}`
	got := volatile.ReplaceAllString(strings.TrimSpace(body), "X")
	got = regexp.MustCompile(`"pinCount":\d+`).ReplaceAllString(got, `"pinCount":N`)
	want = strings.Replace(want, `{"X,`, `{X,`, 1)
	if got != want {
		t.Errorf("aborted receipt:\n got %s\nwant %s", got, want)
	}
	if len(calls) != 0 {
		t.Errorf("an aborted run must not plan or apply: %v", calls)
	}
}

// qits-ci is retired (qits-3827): the pin set needs no ciDaemon, and an
// older orchestrator's ciDaemon, whatever it holds, is ignored: no source,
// no failure, no keep.
func TestTheRetiredCIDaemonIsIgnored(t *testing.T) {
	env, _ := start(t, testkit.Options{}, nil, func(d *app.Deps, s settings.Settings) []strategy { return ciStrategies(d, s) })
	withCI := func(ci string) string {
		return strings.Replace(suppliedPins, `"dependencies":`, `"ciDaemon":`+ci+`,"dependencies":`, 1)
	}
	sources := []string{"qits-platform-deployments", "qits-platform-maintenance", "qits-workspaces", "qits-projects", "qits-system"}
	for name, body := range map[string]string{
		"absent":   suppliedPins,
		"null":     withCI("null"),
		"empty":    withCI("{}"),
		"a pin":    withCI(`{"daemonName":"qits-ci-daemon","daemonVersion":"2026.805.1","previousDaemonVersion":"","source":"adopted"}`),
		"no shape": withCI(`"2026.805.1"`),
	} {
		plan := decode[planReport](t, post(t, env, "/artifacts/api/gc/plan", env.Idp.Admin(t), body))
		if !plan.Executable || len(plan.PinFailures) != 0 || len(plan.Pins) != len(sources) {
			t.Errorf("%s: %+v", name, plan)
			continue
		}
		for i, source := range plan.Pins {
			if source.Source != "supplied: "+sources[i] || !source.Answered {
				t.Errorf("%s: source %d: %+v", name, i, source)
			}
		}
	}
}

// GcSweepExecutorTest.aRunWhosePinSourcesCannotAnswerAbortsWhole..., and the
// plan of the same store (GcPlanControllerTest.anUnreachableQitsCdAborts...).
func TestPinSourcesThatDoNotAnswerFailClosed(t *testing.T) {
	calls := []string{}
	env, _ := start(t, testkit.Options{}, nil, func(d *app.Deps, s settings.Settings) []strategy {
		return append(ciStrategies(d, s), fakeStrategy{t: repositories.Docs, class: "DocsGcStrategy", pinned: true, calls: &calls})
	})
	// Fetch mode: no body. All four readers fail, and nobody names the images in use.
	res, body := env.Request(t, "GET", "/artifacts/api/gc/plan", env.Idp.Agent(t), "")
	if res.StatusCode != 200 {
		t.Fatalf("GET plan: %d %s", res.StatusCode, body)
	}
	plan := decode[planReport](t, body)
	if plan.Executable || plan.Summary.Executable || len(plan.PinFailures) != 5 || len(plan.Pins) != 5 {
		t.Fatalf("plan: %+v", plan)
	}
	wantSources := []string{"qits-platform-deployments", "qits-platform-maintenance", "qits-workspaces", "qits-projects", "nodes-control"}
	for i, source := range plan.Pins {
		if source.Source != wantSources[i] || source.Answered || len(source.Keeps) != 0 || strings.HasPrefix(source.URL, "http://127.0.0.1:1/api/") != (i < 4) {
			t.Errorf("source %d: %+v", i, source)
		}
	}
	if !strings.HasPrefix(plan.Summary.Headline, "NOT EXECUTABLE: a sweep run now would abort before the census and delete nothing — qits-platform-deployments deployment pins: IllegalStateException: qits-platform-deployments unreachable at http://127.0.0.1:1/api/pins: ") {
		t.Errorf("headline: %s", plan.Summary.Headline)
	}
	for _, line := range plan.Types {
		switch line.Type {
		case "docs": // reads pins: not asked to plan
			if !strings.HasPrefix(str(line.Error), "live pins unavailable — qits-platform-deployments deployment pins: ") {
				t.Errorf("docs: %s", str(line.Error))
			}
		case "ci-baselines": // the git host judged with the same pins
			if !strings.HasPrefix(str(line.Error), "live pins unavailable — ") {
				t.Errorf("ci-baselines: %+v", line)
			}
		}
	}
	if len(calls) != 0 {
		t.Errorf("a pin-reading type must not plan without pins: %v", calls)
	}
	sweep := decode[sweepReport](t, post(t, env, "/artifacts/api/gc/sweep", env.Idp.System(t), ""))
	if sweep.Aborted == nil || !strings.HasPrefix(*sweep.Aborted, "the run was aborted before anything was deleted: qits-platform-deployments deployment pins: ") ||
		sweep.Disk != nil || len(sweep.Types) != 11 || sweep.DryRun || len(calls) != 0 {
		t.Errorf("sweep: %+v", sweep)
	}
	// Supplied mode with one member missing: that source is unanswered, the others are not asked over HTTP.
	missing := strings.Replace(suppliedPins, `"workspaceLaunches":`, `"other":`, 1)
	sweep = decode[sweepReport](t, post(t, env, "/artifacts/api/gc/sweep", env.Idp.System(t), missing))
	if str(sweep.Aborted) != "the run was aborted before anything was deleted: supplied: qits-workspaces launch pins: IllegalStateException: no 'workspaceLaunches' document was supplied, so this source is unanswered" {
		t.Errorf("missing member: %s", str(sweep.Aborted))
	}
	// qits-4786: an orchestrator that does not send runnerImages yet: the
	// runner images are unanswered and the sweep deletes nothing.
	withoutRunners := strings.Replace(suppliedPins, `"runnerImages":`, `"other":`, 1)
	sweep = decode[sweepReport](t, post(t, env, "/artifacts/api/gc/sweep", env.Idp.System(t), withoutRunners))
	if str(sweep.Aborted) != "the run was aborted before anything was deleted: supplied: qits-system runner image pins: IllegalStateException: no 'runnerImages' document was supplied, so this source is unanswered" {
		t.Errorf("without runnerImages: %s", str(sweep.Aborted))
	}
	// An empty pins array: a failure for deployments and maintenance, an answer for the launch sources and the runner images.
	empty := `{"pins":{"deployments":{"pins":[]},"ciDaemon":{"daemonName":"","daemonVersion":"","previousDaemonVersion":"","source":"default"},"dependencies":{"pins":[]},"workspaceLaunches":{"pins":[]},"projectLaunches":{"pins":[]},"runnerImages":{"pins":[]}}}`
	plan = decode[planReport](t, post(t, env, "/artifacts/api/gc/plan", env.Idp.Admin(t), empty))
	if len(plan.PinFailures) != 2 || !strings.Contains(plan.PinFailures[0], "answered no deployment pins at all, which a live platform never has; refusing it rather than reading it as nothing pinned") ||
		!strings.Contains(plan.PinFailures[1], "answered no dependency pins at all") {
		t.Errorf("empty arrays: %v", plan.PinFailures)
	}
	answered := 0
	for _, source := range plan.Pins {
		if source.Answered {
			answered++
		}
	}
	if answered != 3 || len(plan.Pins) != 5 {
		t.Errorf("workspaces, projects and system answer with nothing pinned, an older caller's ciDaemon is no source: %d answered of %d", answered, len(plan.Pins))
	}
}

// A sweep runs the types in the fixed order, plan then apply, and one type
// that fails does not stop the others (GcSweepExecutor.execute).
func TestASweepRunsEveryTypeAndOneFailureStopsNoOther(t *testing.T) {
	calls := []string{}
	old := time.Now().Add(-48 * time.Hour)
	gone := engine.Identity{Repository: "daemons", Identity: "d@1", Rule: "dead"}
	held := engine.Identity{Repository: "daemons", Identity: "d@2", Rule: "dead"}
	env, _ := start(t, testkit.Options{}, nil, func(d *app.Deps, s settings.Settings) []strategy {
		return append(ciStrategies(d, s),
			fakeStrategy{t: repositories.SBOMs, class: "SbomGcStrategy", calls: &calls},
			fakeStrategy{t: repositories.OCIImages, class: "OciImageGcStrategy", calls: &calls, applyErr: errors.New("the store is busy"),
				applied: engine.Applied{Errors: []string{"x:1: could not"}}},
			fakeStrategy{t: repositories.MavenPackages, class: "MavenPackagesGcStrategy", calls: &calls, planErr: illegalState{"no"}},
			fakeStrategy{t: repositories.DaemonBinaries, class: "DaemonBinariesGcStrategy", calls: &calls,
				planned: engine.Plan{Dead: []engine.Dead{
					{Identity: gone, StampedAt: old, Blobs: []engine.Blob{{Key: "a", ID: "bb", Size: 10}}},
					{Identity: held, Blobs: []engine.Blob{{Key: "b", ID: "cc", Size: 7}, {Key: "c", ID: "dd", Size: 5}}},
				}},
				applied: engine.Applied{Deleted: []engine.Identity{gone}, Withheld: []engine.Identity{held},
					Freed: []engine.Blob{{Key: "a", ID: "bb", Size: 10}}, AlreadyGone: 1, StillReferenced: 2}},
		)
	})
	sweep := decode[sweepReport](t, post(t, env, "/artifacts/api/gc/sweep", env.Idp.System(t), suppliedPins))
	if sweep.Aborted != nil || sweep.DryRun || len(sweep.Types) != 11 {
		t.Fatalf("sweep: %+v", sweep)
	}
	wantCalls := "plan daemon-binaries,apply daemon-binaries,plan maven-packages,plan oci-images,apply oci-images,plan sboms,apply sboms"
	if strings.Join(calls, ",") != wantCalls {
		t.Errorf("order: %v", calls)
	}
	byType := map[string]typeSweepResult{}
	for _, line := range sweep.Types {
		byType[line.Type] = line
	}
	if d := byType["daemon-binaries"]; len(d.Deleted) != 1 || len(d.WithheldByGraceWindow) != 1 || d.Error != nil || str(d.Strategy) != "DaemonBinariesGcStrategy" {
		t.Errorf("daemons: %+v", d)
	}
	if str(byType["maven-packages"].Error) != "IllegalStateException: no" || str(byType["oci-images"].Error) != "error: the store is busy; x:1: could not" {
		t.Errorf("errors: %q %q", str(byType["maven-packages"].Error), str(byType["oci-images"].Error))
	}
	if str(byType["go-modules"].Note) != "no strategy registered for go-modules" || byType["go-modules"].Strategy != nil {
		t.Errorf("go-modules: %+v", byType["go-modules"])
	}
	want := sweepOutcome{BlobsUnlinked: 1, BytesReclaimed: 10, WithheldByGraceWindow: 2, WithheldBytes: 12, StillReferenced: 2, AlreadyGone: 1, UnlinkedBlobIDs: []string{"bb"}}
	if got, _ := json.Marshal(sweep.Sweep); string(got) != string(mustJSON(want)) {
		t.Errorf("outcome: %s", got)
	}
	if sweep.Disk == nil || sweep.Disk.State != "COMPACTED" || sweep.Disk.DatabaseBytesBefore == 0 {
		t.Errorf("disk: %+v", sweep.Disk)
	}
	if !regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`).MatchString(sweep.RunID) {
		t.Errorf("runId is no UUID version 7: %s", sweep.RunID)
	}
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

// One sweep at a time, in either process: the second caller gets the
// fail-closed receipt. The lock ends with its connection, so a dead process
// cannot wedge the next run.
func TestASecondSweepIsRefusedWhileOneRuns(t *testing.T) {
	calls := []string{}
	env, _ := start(t, testkit.Options{}, nil, func(d *app.Deps, s settings.Settings) []strategy {
		return []strategy{fakeStrategy{t: repositories.Docs, class: "DocsGcStrategy", calls: &calls}}
	})
	// "The other process" holds the lock: its own connection to the same database.
	release, ok, err := app.Lock(context.Background(), env.Pool, engine.SweepLock)
	if err != nil || !ok {
		t.Fatalf("lock: %v %v", ok, err)
	}
	sweep := decode[sweepReport](t, post(t, env, "/artifacts/api/gc/sweep", env.Idp.System(t), suppliedPins))
	if str(sweep.Aborted) != "the run was aborted before anything was deleted: "+busy || sweep.Disk != nil || len(calls) != 0 {
		t.Errorf("while locked: %+v", sweep)
	}
	// A plan is not a sweep: it answers while one runs.
	plan := decode[planReport](t, post(t, env, "/artifacts/api/gc/plan", env.Idp.System(t), suppliedPins))
	if !plan.Executable {
		t.Errorf("plan while locked: %+v", plan.PinFailures)
	}
	release()
	sweep = decode[sweepReport](t, post(t, env, "/artifacts/api/gc/sweep", env.Idp.System(t), suppliedPins))
	// One plan from the plan call above, then the sweep's plan and apply.
	if sweep.Aborted != nil || strings.Join(calls, ",") != "plan docs,plan docs,apply docs" {
		t.Errorf("after the release: %+v %v", sweep.Aborted, calls)
	}
	// And the sweep gave its lock back.
	release, ok, err = app.Lock(context.Background(), env.Pool, engine.SweepLock)
	if err != nil || !ok {
		t.Fatalf("the sweep kept its lock: %v %v", ok, err)
	}
	release()
}

// Every type is judged by its own rule, the closure types too: a sweep
// deletes each dead identity it planned, and no type keeps its dead.
func TestEveryTypeDeletesItsDead(t *testing.T) {
	old := time.Now().Add(-48 * time.Hour)
	dead := func(repository, identity, key string) engine.Dead {
		return engine.Dead{Identity: engine.Identity{Repository: repository, Identity: identity, Rule: "dead"}, StampedAt: old,
			Blobs: []engine.Blob{{Key: key, ID: strings.Repeat(key, 32), Size: 3, StoredAt: old}}}
	}
	given := map[string]*[]engine.Plan{}
	var fakes []strategy
	for _, c := range []struct {
		t        repositories.Type
		class    string
		identity string
		key      string
	}{
		{repositories.Docs, "DocsGcStrategy", "site@1", "aa"},
		{repositories.DaemonBinaries, "DaemonBinariesGcStrategy", "d@1", "cc"},
		{repositories.MavenPackages, "MavenGcStrategy", "g:a:1", "dd"},
		{repositories.NPMPackages, "NpmGcStrategy", "p@1.0.0", "ee"},
		{repositories.GoModules, "GoModulesGcStrategy", "m@v1.0.0", "ff"},
		{repositories.SBOMs, "SbomGcStrategy", "maven/g:a@1", "11"},
	} {
		plans := &[]engine.Plan{}
		given[c.t.Wire()] = plans
		fakes = append(fakes, fakeStrategy{t: c.t, class: c.class, pinned: true, given: plans, planned: engine.Plan{
			Dead: []engine.Dead{dead(c.t.Wire(), c.identity, c.key)}}})
	}
	env, _ := start(t, testkit.Options{}, nil, func(d *app.Deps, s settings.Settings) []strategy { return fakes })

	plan := decode[planReport](t, post(t, env, "/artifacts/api/gc/plan", env.Idp.System(t), suppliedPins))
	if !plan.Executable || len(plan.PinFailures) != 0 {
		t.Fatalf("plan: executable %v, %v", plan.Executable, plan.PinFailures)
	}
	for _, line := range plan.Types {
		if given[line.Type] == nil {
			continue
		}
		if line.Error != nil || len(line.Dead) != 1 || len(line.Kept) != 0 {
			t.Errorf("plan %s: %+v", line.Type, line)
		}
	}

	sweep := decode[sweepReport](t, post(t, env, "/artifacts/api/gc/sweep", env.Idp.System(t), suppliedPins))
	if sweep.Aborted != nil {
		t.Fatalf("the sweep aborted: %s", *sweep.Aborted)
	}
	for wire, plans := range given {
		if len(*plans) != 1 || len((*plans)[0].Dead) != 1 {
			t.Errorf("%s apply: %+v", wire, *plans)
		}
	}
}

func writeOld(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-72 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
}

// THE ORPHAN SWEEP: a file with no row goes once it is old; a young one
// waits; a row with no file is reported and stays; a file in a directory no
// repository owns stays; the OCI store is not walked.
func TestTheOrphanSweepWalksTheVolumeAndTheRowsTogether(t *testing.T) {
	env, _ := start(t, testkit.Options{}, nil, func(d *app.Deps, s settings.Settings) []strategy { return nil })
	ctx := context.Background()
	q := store.New(env.Pool)
	row := func(path, repository string, size int64) {
		t.Helper()
		if _, err := q.InsertStoredFile(ctx, store.InsertStoredFileParams{Path: path, Repository: repository, SizeBytes: size, Sha256: strings.Repeat("ab", 32), Source: "publish", Meta: []byte("{}")}); err != nil {
			t.Fatal(err)
		}
	}
	file := func(rel string) string { return filepath.Join(env.Data, filepath.FromSlash(rel)) }

	writeOld(t, file("maven/maven/g/a/1/a-1.pom"), "kept") // has a row
	row("maven/maven/g/a/1/a-1.pom", "maven", 4)
	writeOld(t, file("maven/maven/g/a/1/a-1.jar"), "orphan!")                                       // no row, old
	if err := os.WriteFile(file("maven/maven/g/a/1/a-1.war"), []byte("young"), 0o644); err != nil { // no row, young
		t.Fatal(err)
	}
	row("npm/npm/pkg/-/pkg-1.0.0.tgz", "npm", 99)                                        // a row, no file, no directory
	row("maven/maven/g/a/2/a-2.pom", "maven", 5)                                         // a row, no file
	writeOld(t, file("maven/ghost/x/y/z.jar"), "unowned")                                // no repository row "ghost"
	writeOld(t, file("blobs/ci-videos/ab/cd"), "ci orphan")                              // a CI repository: walked too
	writeOld(t, file("oci/docker/registry/v2/blobs/sha256/aa/aabb/data"), "an oci blob") // never walked

	// A plan counts and removes nothing.
	plan := decode[planReport](t, post(t, env, "/artifacts/api/gc/plan", env.Idp.Admin(t), suppliedPins))
	o := plan.Untouchable.Orphans
	if o == nil || o.FilesWithoutRow != 3 || o.Removed != 2 || o.RemovedBytes != 16 || o.WithheldByGraceWindow != 1 || o.WithheldBytes != 5 || o.Unowned != 1 || o.UnownedBytes != 7 || o.Error != nil {
		t.Fatalf("plan orphans: %+v", o)
	}
	if strings.Join(o.RowsWithoutFile, ",") != "maven/maven/g/a/2/a-2.pom,npm/npm/pkg/-/pkg-1.0.0.tgz" || plan.Untouchable.BlobCount != 2 || plan.Untouchable.Bytes != 104 || plan.Untouchable.Reason != untouchableReason {
		t.Errorf("rows without file: %+v", plan.Untouchable)
	}
	if plan.Sweep.BlobCount != 2 || plan.Sweep.ReclaimableBytes != 16 || plan.Sweep.WithheldByGraceWindow != 1 || plan.Summary.BlobsSweepable != 2 {
		t.Errorf("plan sweep: %+v", plan.Sweep)
	}
	for _, rel := range []string{"maven/maven/g/a/1/a-1.jar", "blobs/ci-videos/ab/cd"} {
		if _, err := os.Stat(file(rel)); err != nil {
			t.Fatalf("a plan removed %s", rel)
		}
	}

	sweep := decode[sweepReport](t, post(t, env, "/artifacts/api/gc/sweep", env.Idp.System(t), suppliedPins))
	if sweep.Aborted != nil || sweep.Sweep.BlobsUnlinked != 2 || sweep.Sweep.BytesReclaimed != 16 || sweep.Sweep.WithheldByGraceWindow != 1 || sweep.Sweep.WithheldBytes != 5 {
		t.Fatalf("sweep: %+v", sweep.Sweep)
	}
	if got := strings.Join(sweep.Untouchable.Orphans.RemovedPaths, ","); got != "blobs/ci-videos/ab/cd,maven/maven/g/a/1/a-1.jar" {
		t.Errorf("removed paths: %s", got)
	}
	gone := []string{"maven/maven/g/a/1/a-1.jar", "blobs/ci-videos/ab/cd"}
	stay := []string{"maven/maven/g/a/1/a-1.pom", "maven/maven/g/a/1/a-1.war", "maven/ghost/x/y/z.jar", "oci/docker/registry/v2/blobs/sha256/aa/aabb/data"}
	for _, rel := range gone {
		if _, err := os.Stat(file(rel)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s is still there: %v", rel, err)
		}
	}
	for _, rel := range stay {
		if _, err := os.Stat(file(rel)); err != nil {
			t.Errorf("%s went: %v", rel, err)
		}
	}
	// No row was dropped, and the claim left no row behind.
	var rows int
	if err := env.Pool.QueryRow(ctx, "select count(*) from stored_file").Scan(&rows); err != nil || rows != 3 {
		t.Errorf("stored_file rows: %d %v", rows, err)
	}
	// A second run finds nothing more to remove.
	sweep = decode[sweepReport](t, post(t, env, "/artifacts/api/gc/sweep", env.Idp.System(t), suppliedPins))
	if sweep.Sweep.BlobsUnlinked != 0 || sweep.Untouchable.BlobCount != 2 {
		t.Errorf("second run: %+v %+v", sweep.Sweep, sweep.Untouchable)
	}
}

// The claim: a path whose row arrives between the list and the removal is
// not an orphan, and a publish of the same path waits for the removal.
func TestAnOrphanIsRemovedOnlyUnderAClaimOfItsPath(t *testing.T) {
	env, g := start(t, testkit.Options{}, nil, func(d *app.Deps, s settings.Settings) []strategy { return nil })
	ctx := context.Background()
	rel := "maven/maven/g/a/1/a-1.jar"
	path := filepath.Join(env.Data, filepath.FromSlash(rel))
	writeOld(t, path, "bytes")
	info, err := env.Deps.Volume.Stat(rel)
	if err != nil {
		t.Fatal(err)
	}
	grace := engine.GraceAt(time.Now(), time.Hour)

	// 1. A publisher holds the row, not yet committed: the claim waits, then sees the row.
	tx, err := env.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.New(tx).InsertStoredFile(ctx, store.InsertStoredFileParams{Path: rel, Repository: "maven", SizeBytes: 5, Sha256: strings.Repeat("cd", 32), Source: "publish", Meta: []byte("{}")}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	var found orphansFound
	go func() { done <- g.orphanFile(ctx, "maven", info, grace, true, &found) }()
	select {
	case err := <-done:
		t.Fatalf("the removal did not wait for the publisher: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil || found.Removed != 0 || found.FilesWithoutRow != 0 {
		t.Fatalf("a file whose row was on its way was removed: %v %+v", err, found.orphanReport)
	}

	// 2. No row: removed, and no row is left behind by the claim.
	if _, err := env.Pool.Exec(ctx, "delete from stored_file where path = $1", rel); err != nil {
		t.Fatal(err)
	}
	if err := g.orphanFile(ctx, "maven", info, grace, true, &found); err != nil {
		t.Fatal(err)
	}
	var rows int
	_ = env.Pool.QueryRow(ctx, "select count(*) from stored_file where path = $1", rel).Scan(&rows)
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) || found.Removed != 1 || rows != 0 {
		t.Fatalf("the orphan stayed, or the claim left a row: %v %+v rows=%d", err, found.orphanReport, rows)
	}
}

// Who may call, and what a wrong body gets (GcPlanControllerTest).
func TestRolesBodiesAndMethods(t *testing.T) {
	env, _ := start(t, testkit.Options{}, nil, func(d *app.Deps, s settings.Settings) []strategy { return ciStrategies(d, s) })
	admin, agent, system, ci := env.Idp.Admin(t), env.Idp.Agent(t), env.Idp.System(t), env.Idp.CIRun(t)
	// An admin agent's token names qits:agent too (qits-5558).
	adminAgent := env.Idp.Mint(t, []string{testkit.RoleAgent, "qits:admin-agent"}, nil)
	desk := env.Idp.Mint(t, []string{testkit.RoleAgent, "qits:desk", "qits:desk-admin"}, nil)
	for _, c := range []struct {
		name, method, path, bearer, body string
		want                             int
	}{
		{"an agent reads the plan", "GET", "/artifacts/api/gc/plan", agent, "", 200},
		{"a CI run reads the plan", "GET", "/artifacts/api/gc/plan", ci, "", 200},
		{"an agent reads the repositories", "GET", "/artifacts/api/gc/repositories", agent, "", 200},
		{"no credential", "GET", "/artifacts/api/gc/plan", "", "", 401},
		{"an agent may not plan with pins", "POST", "/artifacts/api/gc/plan", agent, suppliedPins, 403},
		{"an agent may not plan repositories", "POST", "/artifacts/api/gc/repositories", agent, suppliedPins, 403},
		{"an admin plans with pins", "POST", "/artifacts/api/gc/plan", admin, suppliedPins, 200},
		{"an admin plans repositories", "POST", "/artifacts/api/gc/repositories", admin, suppliedPins, 200},
		{"an admin agent plans with pins", "POST", "/artifacts/api/gc/plan", adminAgent, suppliedPins, 200},
		{"an admin agent plans repositories", "POST", "/artifacts/api/gc/repositories", adminAgent, suppliedPins, 200},
		{"the desk may not plan with pins", "POST", "/artifacts/api/gc/plan", desk, suppliedPins, 403},
		{"the desk may not plan repositories", "POST", "/artifacts/api/gc/repositories", desk, suppliedPins, 403},
		{"an admin agent may not sweep", "POST", "/artifacts/api/gc/sweep", adminAgent, suppliedPins, 403},
		{"an admin may not sweep", "POST", "/artifacts/api/gc/sweep", admin, suppliedPins, 403},
		{"an agent may not sweep", "POST", "/artifacts/api/gc/sweep", agent, suppliedPins, 403},
		{"a CI run may not sweep", "POST", "/artifacts/api/gc/sweep", ci, suppliedPins, 403},
		{"a service sweeps", "POST", "/artifacts/api/gc/sweep", system, suppliedPins, 200},
		{"reading and executing stay two URLs", "GET", "/artifacts/api/gc/sweep", system, "", 405},
		{"a POST with no body is the plain call", "POST", "/artifacts/api/gc/plan", system, "", 200},
		{"an empty object is the plain call", "POST", "/artifacts/api/gc/plan", system, "{}", 200},
		{"JSON null is the plain call", "POST", "/artifacts/api/gc/plan", system, "null", 200},
		{"pins null is the plain call", "POST", "/artifacts/api/gc/plan", system, `{"pins":null}`, 200},
		{"malformed JSON", "POST", "/artifacts/api/gc/plan", system, `{"pins":`, 400},
		{"an array", "POST", "/artifacts/api/gc/sweep", system, `[]`, 400},
		{"pins is no object", "POST", "/artifacts/api/gc/repositories", system, `{"pins":5}`, 400},
	} {
		res, body := env.Request(t, c.method, c.path, c.bearer, c.body)
		if res.StatusCode != c.want {
			t.Errorf("%s: %d, want %d: %s", c.name, res.StatusCode, c.want, body)
		}
		if c.want == 400 && !strings.HasPrefix(body, `{"message":"the gc request body must be {\"pins\":{\"deployments\":…,\"dependencies\":…,\"workspaceLaunches\":…,\"projectLaunches\":…,\"runnerImages\":…}} or absent: `) {
			t.Errorf("%s: body %s", c.name, body)
		}
	}
	_, body := env.Request(t, "POST", "/artifacts/api/gc/plan", system, `{"pins":5}`)
	if !strings.Contains(body, "'pins' must be an object holding 'deployments', 'dependencies', 'workspaceLaunches', 'projectLaunches' and 'runnerImages'") {
		t.Errorf("pins:5 body: %s", body)
	}
	_, body = env.Request(t, "POST", "/artifacts/api/gc/plan", system, `[1]`)
	if !strings.Contains(body, "the gc request body must be a JSON object") {
		t.Errorf("array body: %s", body)
	}
}

// GcSweepExecutorTest.theStubsPlanNothingAtZeroRowsAndRefuseOnceRowsExist.
func TestTheCIStubsPlanNothingAtZeroRows(t *testing.T) {
	env, _ := start(t, testkit.Options{}, nil, func(d *app.Deps, s settings.Settings) []strategy { return ciStrategies(d, s) })
	for _, st := range ciStrategies(env.Deps, settings.Defaults(testkit.Domain))[1:] { // the first is the baselines rule
		plan, err := st.plan(context.Background(), pins.None())
		if err != nil || len(plan.Dead) != 0 || len(plan.Kept) != 0 || st.readsPins() {
			t.Errorf("%s: %+v %v", st.name(), plan, err)
		}
		if _, err := st.apply(context.Background(), engine.Plan{Dead: []engine.Dead{{}}}, engine.Grace{}); err == nil ||
			message(err) != "IllegalStateException: "+st.name()+" condemned 1 identities but does not implement apply(); a strategy that can kill must own its deletion mechanics" {
			t.Errorf("%s apply: %v", st.name(), err)
		}
	}
}

func TestHumanBytes(t *testing.T) {
	for value, want := range map[int64]string{0: "0 B", 1023: "1023 B", 1024: "1.0 KiB", 1536: "1.5 KiB", 5 << 20: "5.0 MiB", 3 << 30: "3.0 GiB", 2 << 40: "2.0 TiB", 4096 << 40: "4096.0 TiB"} {
		if got := humanBytes(value); got != want {
			t.Errorf("humanBytes(%d) = %q, want %q", value, got, want)
		}
	}
}
