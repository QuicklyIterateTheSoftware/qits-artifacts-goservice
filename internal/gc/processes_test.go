package gc

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/pins"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/settings"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/ingress"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/pgtest"
)

// secondProcess is a second service process on the same volume and
// database, as during a deploy: its own view of the volume, its own publish
// guard, its own GC. It returns the address.
func secondProcess(t *testing.T, env *testkit.Env) string {
	t.Helper()
	volume, err := blobfs.Open(env.Data)
	if err != nil {
		t.Fatal(err)
	}
	d := *env.Deps
	d.Volume = volume
	d.Files = &files.Files{Volume: volume, DB: env.Pool}
	d.Guard = &ingress.PublishGuard{Validator: env.Deps.Auth, Log: env.Deps.Log}
	mux := http.NewServeMux()
	s := settings.Defaults(testkit.Domain)
	unanswered(&s)
	for _, f := range append([]app.Family{repositories.Family(), FamilyWith(s)}, storeFamilies()...) {
		f.Register(mux, &d)
	}
	srv := httptest.NewServer(d.Guard.Middleware(mux))
	t.Cleanup(srv.Close)
	return srv.URL
}

// TWO PROCESSES, ONE STORE. Both publish new versions without a pause while
// both are asked to sweep, again and again. Afterwards: every publish
// answered 201; every version published during the sweeps is whole (the
// grace window holds what the belt no longer does); the old dead versions
// are gone; one sweep ran at a time; no file lacks its row and no row its
// file.
func TestTwoProcessesSweepAndPublishAtOnce(t *testing.T) {
	env := realStore(t, testkit.Options{}, nil)
	first := publisherOf(t, env)
	second := publisher{t: t, url: secondProcess(t, env), ci: first.ci}
	for n := 1; n <= 4; n++ {
		must(t, first.generation(n))
	}
	ageEverything(t, env, 30*24*time.Hour)

	const last = 16
	system := env.Idp.System(t)
	var wg sync.WaitGroup
	publishErrors := make(chan error, 2*last)
	publishing := atomic.Bool{}
	publishing.Store(true)
	wg.Add(1)
	go func() { // the publishers: generation n through one process, n+1 through the other
		defer wg.Done()
		defer publishing.Store(false)
		for n := 5; n <= last; n++ {
			p := first
			if n%2 == 0 {
				p = second
			}
			if err := p.generation(n); err != nil {
				publishErrors <- err
			}
		}
	}()
	var ran, refused atomic.Int32
	sweepErrors := make(chan string, 64)
	for _, url := range []string{env.URL, second.url} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for publishing.Load() {
				status, body := publisher{t: t, url: url, ci: system}.send("POST", "/artifacts/api/gc/sweep", []byte(e2ePins), "application/json")
				if status != 200 {
					sweepErrors <- fmt.Sprintf("sweep: %d %s", status, body)
					return
				}
				report := decode[sweepReport](t, body)
				switch {
				case report.Aborted == nil:
					ran.Add(1)
					for _, line := range report.Types {
						if line.Error != nil {
							sweepErrors <- line.Type + ": " + *line.Error
						}
					}
					if report.Untouchable.Orphans != nil && report.Untouchable.Orphans.Removed != 0 {
						sweepErrors <- fmt.Sprintf("the orphan sweep removed a file during publishes: %v", report.Untouchable.Orphans.RemovedPaths)
					}
				case strings.HasSuffix(*report.Aborted, busy):
					refused.Add(1)
				default:
					sweepErrors <- *report.Aborted
				}
			}
		}()
	}
	wg.Wait()
	close(publishErrors)
	close(sweepErrors)
	for err := range publishErrors {
		t.Errorf("a publish failed during a sweep: %v", err)
	}
	for problem := range sweepErrors {
		t.Errorf("a sweep: %s", problem)
	}
	if ran.Load() == 0 {
		t.Fatal("no sweep ran")
	}
	t.Logf("%d sweeps ran, %d were refused because one was running", ran.Load(), refused.Load())

	// Version 1 is pinned, 2 and 3 are old and dead, 4 is old and off the
	// belt by now: also dead (but docs keep no pin, and SBOMs follow npm).
	// 5 to 16 were published during the sweeps: all of them stand.
	var calver, goVersions []string
	for n := 5; n <= last; n++ {
		calver = append(calver, fmt.Sprintf("2026.1.%d", n))
		goVersions = append(goVersions, fmt.Sprintf("v0.%d.0", n))
	}
	sortStrings(calver)
	sortStrings(goVersions)
	young := strings.Join(calver, " ")
	wantStanding(t, env, map[string]string{
		"daemons": "2026.1.1 " + young, "maven": "2026.1.1 " + young, "npm": "2026.1.1 " + young, "oci": "2026.1.1 " + young,
		"sboms": "2026.1.1 " + young, "docs": young, "go": "v0.1.0 " + strings.Join(goVersions, " "),
	})
	rowsAndFilesAgree(t, env)
	agent := env.Idp.Agent(t)
	for n := 5; n <= last; n++ {
		v := fmt.Sprintf("2026.1.%d", n)
		for _, path := range []string{
			"/artifacts/daemons/ci-daemon/" + v,
			"/artifacts/maven/maven/" + mavenRel("lib", v, ".jar"),
			"/artifacts/npm/npm/pkg/-/pkg-" + v + ".tgz",
			"/v2/qits/app/manifests/" + v,
		} {
			if res, _ := env.Request(t, "GET", path, agent, ""); res.StatusCode != 200 {
				t.Errorf("GET %s: %d", path, res.StatusCode)
			}
		}
		_, config, layer, _ := digestsOf("app", v)
		for _, digest := range []string{config, layer} {
			if res, _ := env.Request(t, "GET", "/v2/qits/app/blobs/"+digest, agent, ""); res.StatusCode != 200 {
				t.Errorf("the blob %s of the image pushed during a sweep: %d", digest, res.StatusCode)
			}
		}
	}
	// The lock is free again.
	release, ok, err := app.Lock(context.Background(), env.Pool, engine.SweepLock)
	if err != nil || !ok {
		t.Fatalf("a sweep kept the lock: %v %v", ok, err)
	}
	release()
}

func sortStrings(s []string) {
	for i := range s {
		for j := i + 1; j < len(s); j++ {
			if s[j] < s[i] {
				s[i], s[j] = s[j], s[i]
			}
		}
	}
}

// --- a sweep that is killed ---

const (
	childDSN    = "GC_KILLED_SWEEP_DSN"
	childSchema = "GC_KILLED_SWEEP_SCHEMA"
	childData   = "GC_KILLED_SWEEP_DATA"
	midSweep    = "MID-SWEEP"
)

// stopsMidway is a strategy that deletes the first dead identity of its
// type, says so, and then never returns: the parent kills the process there.
type stopsMidway struct{ strategy }

func (s stopsMidway) apply(ctx context.Context, plan engine.Plan, grace engine.Grace) (engine.Applied, error) {
	if len(plan.Dead) < 2 {
		panic("the test needs two dead identities of " + s.typ().Wire())
	}
	first := plan
	first.Dead = plan.Dead[:1]
	if applied, err := s.strategy.apply(ctx, first, grace); err != nil || len(applied.Deleted) != 1 {
		panic(fmt.Sprintf("the first delete: %+v %v", applied, err))
	}
	fmt.Println(midSweep)
	select {}
}

// TestKilledSweepChild is the process that dies. It does nothing unless the
// parent test started it.
func TestKilledSweepChild(t *testing.T) {
	if os.Getenv(childDSN) == "" {
		t.Skip("only as the child process of TestASweepKilledMidwayLeavesAConsistentStore")
	}
	ctx := context.Background()
	cfg, err := pgxpool.ParseConfig(os.Getenv(childDSN))
	must(t, err)
	cfg.ConnConfig.RuntimeParams["search_path"] = os.Getenv(childSchema)
	pool, err := db.Open(ctx, cfg)
	must(t, err)
	volume, err := blobfs.Open(os.Getenv(childData))
	must(t, err)
	d := &app.Deps{
		Config: testkit.Config(volume.Root()), DB: pool, Volume: volume, Files: &files.Files{Volume: volume, DB: pool},
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	g := For(d)
	g.Configure(func(s *settings.Settings) { *s = settings.Defaults(testkit.Domain) })
	g.build = func(d *app.Deps, s settings.Settings) []strategy {
		all := strategiesOf(d, s)
		for i, st := range all {
			// maven-packages: daemons, docs and go-modules are done by then;
			// npm, OCI and SBOMs are not started.
			if st.typ().Wire() == "maven-packages" {
				all[i] = stopsMidway{st}
			}
		}
		return all
	}
	supplied, err := pins.ParseSupplied([]byte(e2ePins))
	must(t, err)
	_, _ = g.newRun().sweep(ctx, supplied)
	t.Fatal("the sweep returned; it should have been killed")
}

// A SWEEP THAT DIES. A second process starts a sweep and is killed (SIGKILL)
// in the middle of the Maven type, after some families are done and before
// others began. Then: the store is consistent (no row without its file, no
// file without its row); the lock died with the process, so the next sweep
// runs at once (no RUNNING marker to wedge it, qits-1663); and that sweep
// finishes the work.
func TestASweepKilledMidwayLeavesAConsistentStore(t *testing.T) {
	env := realStore(t, testkit.Options{}, nil)
	p := publisherOf(t, env)
	for n := 1; n <= 5; n++ {
		must(t, p.generation(n))
	}
	ageEverything(t, env, 30*24*time.Hour)
	var schema string
	must(t, env.Pool.QueryRow(context.Background(), "select current_schema()").Scan(&schema))

	child := exec.Command(os.Args[0], "-test.run", "^TestKilledSweepChild$", "-test.count=1")
	child.Env = append(os.Environ(), childDSN+"="+pgtest.DSN(t), childSchema+"="+schema, childData+"="+env.Data)
	out, err := child.StdoutPipe()
	must(t, err)
	child.Stderr = os.Stderr
	must(t, child.Start())
	reached := make(chan bool, 1)
	go func() {
		lines := bufio.NewScanner(out)
		for lines.Scan() {
			if strings.Contains(lines.Text(), midSweep) {
				reached <- true
				return
			}
			t.Log("child: " + lines.Text())
		}
		reached <- false
	}()
	select {
	case ok := <-reached:
		if !ok {
			_ = child.Wait()
			t.Fatal("the child ended before the middle of its sweep")
		}
	case <-time.After(60 * time.Second):
		_ = child.Process.Kill()
		t.Fatal("the child did not reach the middle of its sweep")
	}
	// While the child holds the lock, this process may not sweep.
	system := env.Idp.System(t)
	held := decode[sweepReport](t, post(t, env, "/artifacts/api/gc/sweep", system, e2ePins))
	if held.Aborted == nil || !strings.HasSuffix(*held.Aborted, busy) {
		t.Errorf("a sweep ran beside the child's: %+v", held.Aborted)
	}
	must(t, child.Process.Signal(syscall.SIGKILL))
	_ = child.Wait()

	// What the dead sweep left: Maven has exactly one version less; the
	// types before it are done, the types after it untouched.
	left := "2026.1.1 2026.1.4 2026.1.5"
	all := "2026.1.1 2026.1.2 2026.1.3 2026.1.4 2026.1.5"
	wantStanding(t, env, map[string]string{"daemons": left, "docs": "2026.1.4 2026.1.5", "go": "v0.1.0 v0.4.0 v0.5.0",
		"npm": all, "oci": all, "sboms": all})
	if got := standing(t, env)["maven"]; len(got) != 4 {
		t.Errorf("maven after the kill: %v, want four versions", got)
	}
	rowsAndFilesAgree(t, env)

	// The next sweep is not refused: Postgres gave the lock back when the
	// connection of the dead process closed.
	var sweep sweepReport
	deadline := time.Now().Add(10 * time.Second)
	for {
		sweep = decode[sweepReport](t, post(t, env, "/artifacts/api/gc/sweep", system, e2ePins))
		if sweep.Aborted == nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if sweep.Aborted != nil {
		t.Fatalf("the sweep after the kill: %s", *sweep.Aborted)
	}
	for _, line := range sweep.Types {
		if line.Error != nil {
			t.Errorf("%s: %s", line.Type, *line.Error)
		}
	}
	if o := sweep.Untouchable.Orphans; o == nil || o.FilesWithoutRow != 0 || sweep.Untouchable.BlobCount != 0 {
		t.Errorf("the kill left orphans: %+v", sweep.Untouchable)
	}
	wantStanding(t, env, map[string]string{"daemons": left, "docs": "2026.1.4 2026.1.5", "go": "v0.1.0 v0.4.0 v0.5.0",
		"maven": left, "npm": left, "oci": left, "sboms": left})
	rowsAndFilesAgree(t, env)
}
