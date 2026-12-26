package gc

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/pins"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/settings"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

// withBaselines adds the pin member "baselines" to a request body.
func withBaselines(body, member string) string {
	return strings.TrimSuffix(body, "}}") + `,"baselines":` + member + "}}"
}

// baselinePins is a git host's answer made at the given time.
func baselinePins(at time.Time, ids ...string) string {
	if ids == nil {
		ids = []string{}
	}
	list, _ := json.Marshal(ids)
	return fmt.Sprintf(`{"generatedAt":%q,"refs":%d,"blobs":%s}`, at.UTC().Format(time.RFC3339Nano), len(ids)+3, list)
}

// baselineID is the blob id of publisher.baseline's upload.
func baselineID(content string) string {
	return strings.TrimPrefix(digestOf([]byte(`{"baseline":"`+content+`"}`)), "sha256:")
}

func baselineLine[T any](t *testing.T, lines []T, typeOf func(T) string) T {
	t.Helper()
	for _, line := range lines {
		if typeOf(line) == "ci-baselines" {
			return line
		}
	}
	t.Fatal("no ci-baselines line")
	panic("unreachable")
}

func planned(t *testing.T, env *testkit.Env, body string) (planReport, typePlan) {
	t.Helper()
	report := decode[planReport](t, post(t, env, "/artifacts/api/gc/plan", env.Idp.System(t), body))
	return report, baselineLine(t, report.Types, func(l typePlan) string { return l.Type })
}

func swept(t *testing.T, env *testkit.Env, body string) (sweepReport, typeSweepResult) {
	t.Helper()
	report := decode[sweepReport](t, post(t, env, "/artifacts/api/gc/sweep", env.Idp.System(t), body))
	return report, baselineLine(t, report.Types, func(l typeSweepResult) string { return l.Type })
}

func num(n *int32) int {
	if n == nil {
		return -1
	}
	return int(*n)
}

func baselinesLeft(t *testing.T, env *testkit.Env) int {
	t.Helper()
	rows := column(t, env, `select path from stored_file where repository = 'ci-baselines'`)
	for _, path := range rows {
		if _, err := os.Stat(filepath.Join(env.Data, filepath.FromSlash(path))); err != nil {
			t.Errorf("a row without its file: %s", path)
		}
	}
	records := column(t, env, `select distinct blob_id from blobs_record where repository = 'ci-baselines'`)
	if len(records) != len(rows) {
		t.Errorf("%d blobs with records, %d files", len(records), len(rows))
	}
	return len(rows)
}

func TestBaselinesGoWhenNoReferenceNamesThem(t *testing.T) {
	env := realStore(t, testkit.Options{}, nil)
	p := publisherOf(t, env)
	for _, content := range []string{"named", "unnamed", "unnamed", "other"} {
		must(t, p.baseline(content))
	}
	ageEverything(t, env, 30*24*time.Hour)
	must(t, p.baseline("young"))
	missing := strings.Repeat("0", 64)
	body := withBaselines(e2ePins, baselinePins(time.Now(), baselineID("named"), missing))

	report, line := planned(t, env, body)
	if !report.Executable || line.Error != nil || num(line.DeadCount) != 3 || num(line.KeptCount) != 1 || len(line.Dead) != 3 || len(line.Kept) != 1 ||
		line.BlobsSweepable != 3 || report.Sweep.BlobCount != 2 || report.Sweep.WithheldByGraceWindow != 1 || len(report.Sweep.BlobIDs) != 0 {
		t.Fatalf("plan: %+v\n%+v", line, report.Sweep)
	}
	if kept := line.Kept[0]; kept.Identity != "sha256:"+baselineID("named") || kept.Rule != pins.ByBaselineRef || line.Dead[0].Rule != baselineUnnamed {
		t.Errorf("rules: %+v %+v", kept, line.Dead[0])
	}
	if want := "2 baselines are named on 5 branches and kept tags, and 1 of them are not in the store. "; !strings.HasPrefix(str(line.Note), want) {
		t.Errorf("note: %s", str(line.Note))
	}
	if report.Summary.IdentitiesCondemned != 3 || !strings.Contains(strings.Join(report.Summary.Types, "\n"), "ci-baselines (pinned): 3 identities condemned, 1 kept, 3 blobs freed") {
		t.Errorf("summary: %+v", report.Summary)
	}
	for _, c := range report.Configuration {
		if c.Type == "ci-baselines" && (str(c.Strategy) != "pinned" || c.Window != nil || c.Rule != baselinesRule) {
			t.Errorf("configuration: %+v", c)
		}
	}
	if baselinesLeft(t, env) != 4 {
		t.Fatal("a plan deleted")
	}

	receipt, done := swept(t, env, body)
	if done.Error != nil || num(done.DeletedCount) != 2 || len(done.Deleted) != 2 || num(done.WithheldCount) != 1 || num(done.KeptCount) != 1 ||
		num(done.RemainingCount) != 0 || receipt.Sweep.BlobsUnlinked != 2 || receipt.Sweep.BytesReclaimed == 0 ||
		receipt.Sweep.WithheldByGraceWindow != 1 || len(receipt.Sweep.UnlinkedBlobIDs) != 0 {
		t.Fatalf("sweep: %+v\n%+v", done, receipt.Sweep)
	}
	if baselinesLeft(t, env) != 2 {
		t.Error("the named one and the young one stay")
	}
	for content, want := range map[string]int{"named": 200, "young": 200, "unnamed": 404, "other": 404} {
		if res, _ := env.Request(t, "GET", "/artifacts/api/repositories/ci-baselines/blobs/"+baselineID(content), env.Idp.CIRun(t), ""); res.StatusCode != want {
			t.Errorf("%s: %d", content, res.StatusCode)
		}
	}
	rowsAndFilesAgree(t, env)
}

// The other types run, and no baseline goes: no pins, bad pins, an empty
// list, the rule switched off.
func TestBaselinesStayWithoutAUsableAnswer(t *testing.T) {
	now := time.Now()
	for name, c := range map[string]struct {
		body    string
		off     bool
		problem string
		note    string
	}{
		"absent":       {body: e2ePins, note: baselinesNoPinsNote},
		"null":         {body: withBaselines(e2ePins, "null"), note: baselinesNoPinsNote},
		"malformed":    {body: withBaselines(e2ePins, `{"generatedAt":"2026-12-26T12:00:00Z","refs":1}`), problem: "has no 'blobs' array"},
		"empty":        {body: withBaselines(e2ePins, baselinePins(now)), problem: "the git host names no baseline at all, and ci-baselines holds 1"},
		"switched off": {body: withBaselines(e2ePins, baselinePins(now, strings.Repeat("0", 64))), off: true, note: excludedNote + baselinesOffNote},
	} {
		t.Run(name, func(t *testing.T) {
			env := realStore(t, testkit.Options{}, func(s *settings.Settings) {
				if c.off {
					s.Types["ci-baselines"] = settings.TypeEntry{Strategy: settings.Excluded}
				}
			})
			p := publisherOf(t, env)
			must(t, p.baseline("one"))
			for n := 1; n <= 5; n++ {
				must(t, p.daemon("ci-daemon", fmt.Sprintf("2026.1.%d", n)))
			}
			ageEverything(t, env, 30*24*time.Hour)
			report, line := planned(t, env, c.body)
			receipt, done := swept(t, env, c.body)
			if !report.Executable || receipt.Aborted != nil {
				t.Fatalf("the run stopped: %v %v", report.PinFailures, str(receipt.Aborted))
			}
			if c.problem != "" {
				if !strings.Contains(str(line.Error), c.problem) || !strings.Contains(str(done.Error), c.problem) || line.KeptCount != nil || done.DeletedCount != nil {
					t.Errorf("refusal: %+v %+v", line, done)
				}
			} else if line.Error != nil || done.Error != nil || str(line.Note) != c.note || str(done.Note) != c.note ||
				num(line.KeptCount) != 1 || num(done.KeptCount) != 1 || num(done.DeletedCount) != 0 {
				t.Errorf("keep all: %+v %+v", line, done)
			}
			if baselinesLeft(t, env) != 1 {
				t.Error("a baseline went")
			}
			// 2026.1.1 is pinned, 4 and 5 are the newest two.
			if got := column(t, env, `select path from stored_file where repository = 'daemons'`); len(got) != 3 {
				t.Errorf("the daemons did not run: %v", got)
			}
		})
	}
}

func TestAnEmptyAnswerIsFineForAnEmptyStore(t *testing.T) {
	env := realStore(t, testkit.Options{}, nil)
	if _, line := swept(t, env, withBaselines(e2ePins, baselinePins(time.Now()))); line.Error != nil || num(line.KeptCount) != 0 {
		t.Errorf("%+v", line)
	}
}

// The grace period counts back from the git host's answer. A baseline used 5
// hours before an answer that is 3 hours old was used 8 hours ago, and its
// commit may have landed just after that answer.
func TestTheGraceCountsFromTheGitHostsAnswer(t *testing.T) {
	env := realStore(t, testkit.Options{}, nil)
	must(t, publisherOf(t, env).baseline("on its way"))
	ageEverything(t, env, 8*time.Hour)
	other := strings.Repeat("0", 64)
	old := withBaselines(e2ePins, baselinePins(time.Now().Add(-3*time.Hour), other))
	if report, line := planned(t, env, old); num(line.DeadCount) != 1 || report.Sweep.WithheldByGraceWindow != 1 || report.Sweep.BlobCount != 0 {
		t.Errorf("plan: %+v %+v", line, report.Sweep)
	}
	if _, line := swept(t, env, old); num(line.WithheldCount) != 1 || num(line.DeletedCount) != 0 {
		t.Errorf("sweep: %+v", line)
	}
	if _, line := swept(t, env, withBaselines(e2ePins, baselinePins(time.Now().Add(-time.Hour), other))); num(line.DeletedCount) != 1 {
		t.Errorf("after the grace: %+v", line)
	}
	// A git host whose clock is ahead does not shorten the grace.
	must(t, publisherOf(t, env).baseline("on its way"))
	ageEverything(t, env, 5*time.Hour)
	if _, line := swept(t, env, withBaselines(e2ePins, baselinePins(time.Now().Add(9*time.Hour), other))); num(line.WithheldCount) != 1 {
		t.Errorf("an answer from the future: %+v", line)
	}
}

// One sweep deletes up to its limit; the next ones go on. A use between the
// plan and the delete saves a blob.
func TestASweepDeletesUpToItsLimitAndLooksAgainBeforeEachDelete(t *testing.T) {
	env := realStore(t, testkit.Options{}, nil)
	g := For(env.Deps)
	p := publisherOf(t, env)
	for i := range 5 {
		must(t, p.baseline(fmt.Sprintf("old %d", i)))
	}
	ageEverything(t, env, 48*time.Hour)
	g.build = func(d *app.Deps, s settings.Settings) []strategy {
		all := strategiesOf(d, s)
		for _, st := range all {
			if b, ok := st.(*baselines); ok {
				b.limit = 2
			}
		}
		return all
	}
	body := withBaselines(e2ePins, baselinePins(time.Now(), strings.Repeat("0", 64)))
	for run, want := range [][3]int{{2, 3, 3}, {2, 1, 1}, {1, 0, 0}} {
		_, line := swept(t, env, body)
		if got := [3]int{num(line.DeletedCount), num(line.RemainingCount), baselinesLeft(t, env)}; got != want {
			t.Errorf("run %d: %v, want %v", run, got, want)
		}
	}

	must(t, p.baseline("asked for"))
	must(t, p.baseline("gone meanwhile"))
	must(t, p.baseline("goes"))
	ageEverything(t, env, 48*time.Hour)
	ctx := context.Background()
	b := newBaselines(env.Deps, g.current())
	pinned := pins.None()
	pinned.Baselines = &pins.Baselines{At: time.Now(), Blobs: pins.Set{strings.Repeat("0", 64): {}}}
	plan, err := b.plan(ctx, pinned)
	if err != nil || len(plan.Dead) != 3 {
		t.Fatalf("%+v %v", plan, err)
	}
	if res, _ := env.Request(t, "HEAD", "/artifacts/api/repositories/ci-baselines/blobs/"+baselineID("asked for"), env.Idp.CIRun(t), ""); res.StatusCode != http.StatusOK {
		t.Fatal(res.StatusCode)
	}
	second := newBaselines(env.Deps, g.current()) // the plan of another run took one
	second.asOf = b.asOf
	one := plan
	one.Dead = nil
	for _, dead := range plan.Dead {
		if dead.Identity.Identity == "sha256:"+baselineID("gone meanwhile") {
			one.Dead = append(one.Dead, dead)
		}
	}
	grace := engine.GraceAt(time.Now(), settings.DefaultGrace)
	if applied, err := second.apply(ctx, one, grace); err != nil || len(applied.Deleted) != 1 {
		t.Fatalf("%+v %v", applied, err)
	}
	applied, err := b.apply(ctx, plan, grace)
	if err != nil || len(applied.Deleted) != 1 || len(applied.Freed) != 1 || applied.AlreadyGone != 1 || len(applied.Withheld) != 1 ||
		applied.Withheld[0].Identity != "sha256:"+baselineID("asked for") || len(applied.Errors) != 0 {
		t.Errorf("%+v %v", applied, err)
	}
	if baselinesLeft(t, env) != 1 {
		t.Error("the one asked for must stay")
	}
}

// A database that is away ends the deletes after some errors, and all that is
// left counts as remaining.
func TestABrokenDatabaseEndsTheDeletes(t *testing.T) {
	env := realStore(t, testkit.Options{}, nil)
	b := newBaselines(env.Deps, settings.Defaults(testkit.Domain))
	b.asOf = time.Now()
	plan := engine.NothingDies()
	for i := range baselineErrors + 7 {
		plan.Dead = append(plan.Dead, engine.Dead{Identity: engine.Identity{Repository: "ci-baselines", Identity: fmt.Sprintf("sha256:%064x", i)}})
	}
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	applied, err := b.apply(gone, plan, engine.GraceAt(b.asOf, time.Hour))
	if err != nil || len(applied.Errors) != baselineErrors || applied.Remaining != 7 || len(applied.Deleted) != 0 {
		t.Errorf("%d errors, %d remaining, %v", len(applied.Errors), applied.Remaining, err)
	}
	if _, err := b.plan(gone, pins.None()); err == nil {
		t.Error("a plan without the database")
	}
	delete(b.settings.Types, "ci-baselines")
	if _, err := b.plan(context.Background(), pins.None()); err == nil {
		t.Error("a plan without a policy")
	}
}

// The lists of a report are short, whatever the store holds.
func TestAReportListsFewBaselinesAndCountsAll(t *testing.T) {
	env := realStore(t, testkit.Options{}, nil)
	seedBaselines(t, env, 700, 48*time.Hour)
	named := column(t, env, `select sha256 from stored_file where repository = 'ci-baselines' order by 1 limit 300`)
	body := withBaselines(e2ePins, baselinePins(time.Now(), named...))
	report, line := planned(t, env, body)
	if num(line.DeadCount) != 400 || num(line.KeptCount) != 300 || len(line.Dead) != baselinesListed || len(line.Kept) != baselinesListed ||
		report.Summary.IdentitiesCondemned != 400 {
		t.Errorf("plan: %d %d, listed %d %d", num(line.DeadCount), num(line.KeptCount), len(line.Dead), len(line.Kept))
	}
	for _, repository := range report.Repositories {
		if repository.Repository == "ci-baselines" && (repository.IdentitiesCondemned != 400 || repository.IdentitiesKept != 300 || repository.BlobsSweepable != 400) {
			t.Errorf("repository: %+v", repository)
		}
	}
	receipt, done := swept(t, env, body)
	if num(done.DeletedCount) != 400 || len(done.Deleted) != baselinesListed || receipt.Sweep.BlobsUnlinked != 400 {
		t.Errorf("sweep: %d, listed %d, %+v", num(done.DeletedCount), len(done.Deleted), receipt.Sweep)
	}
}

// seedBaselines puts n small baselines with their rows in place, faster than
// the route does. Every second one has a second record.
func seedBaselines(t testing.TB, env *testkit.Env, n int, old time.Duration) {
	t.Helper()
	ctx := context.Background()
	var ids []string
	for i := range n {
		body := []byte(fmt.Sprintf("wOF2 %d", i))
		id := strings.TrimPrefix(digestOf(body), "sha256:")
		dir := filepath.Join(env.Data, "blobs", "ci-baselines", id[:2])
		must(t, os.MkdirAll(dir, 0o750))
		must(t, os.WriteFile(filepath.Join(dir, id), body, 0o640))
		ids = append(ids, id)
	}
	for _, sql := range []string{
		`insert into stored_file (path, repository, size_bytes, sha256, content_type, stored_at)
		 select 'blobs/ci-baselines/' || left(id, 2) || '/' || id, 'ci-baselines', 10, id, 'font/woff2', now() - $2::interval from unnest($1::text[]) id`,
		`insert into blobs_record (id, repository, blob_id, mediatype, size_bytes, created_at, meta)
		 select 'a' || n, 'ci-baselines', id, 'font/woff2', 10, now() - $2::interval, '{"qits.path":"a/b.woff2","git.repository.name":"x"}'
		   from unnest($1::text[]) with ordinality u(id, n)`,
		`insert into blobs_record (id, repository, blob_id, mediatype, size_bytes, created_at)
		 select 'b' || n, 'ci-baselines', id, 'font/woff2', 10, now() - $2::interval from unnest($1::text[]) with ordinality u(id, n) where n % 2 = 0`,
	} {
		if _, err := env.Pool.Exec(ctx, sql, ids, old); err != nil {
			t.Fatal(err)
		}
	}
}
