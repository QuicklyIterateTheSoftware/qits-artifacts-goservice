package gogc

import (
	"archive/zip"
	"bytes"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/contenthash"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/pins"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/settings"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gomod"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// The Java test's modules, under the platform prefix of a test service: a
// publish outside it is refused.
const (
	repo     = "go"
	lib      = "qits." + testkit.Domain + "/lib"
	consumer = "qits." + testkit.Domain + "/app"
)

// fixture is a running service with the adapter of one run.
type fixture struct {
	t   *testing.T
	env *testkit.Env
	ci  string
	a   *Adapter
}

func start(t *testing.T) *fixture {
	t.Helper()
	env := testkit.Start(t, testkit.Options{Families: []app.Family{repositories.Family(), contenthash.Family(), gomod.Family()}})
	return &fixture{t, env, env.Idp.CIRun(t), New(env.Deps, settings.Defaults(testkit.Domain))}
}

// goMod is the Java fixture's go.mod: a require block, every line "// indirect".
func goMod(module string, requires ...string) string {
	text := "module " + module + "\n\ngo 1.22\n"
	if len(requires) > 0 {
		text += "\nrequire (\n"
		for _, r := range requires {
			text += "\t" + r + " // indirect\n"
		}
		text += ")\n"
	}
	return text
}

func (f *fixture) put(path string, body []byte, headers ...string) {
	f.t.Helper()
	req, err := http.NewRequest("PUT", f.env.URL+gomod.Mount+"/"+repo+"/"+path, bytes.NewReader(body))
	if err != nil {
		f.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+f.ci)
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	if res, out := f.env.Do(f.t, req); res.StatusCode != 201 {
		f.t.Fatalf("PUT %s: %d %s", path, res.StatusCode, out)
	}
}

func (f *fixture) status(path string) int {
	f.t.Helper()
	res, _ := f.env.Request(f.t, "GET", gomod.Mount+"/"+repo+"/"+path, f.env.Idp.Agent(f.t), "")
	return res.StatusCode
}

// noGoMod publishes a version without its .mod file.
const noGoMod = "\x00no go.mod"

// publish publishes one version through the real routes with a CI-run
// token: its .mod (unless mod is noGoMod) and its .zip. Then it moves every
// stamp of the version days into the past, which no route can do.
func (f *fixture) publish(module, version, mod string, days int, zipHeaders ...string) {
	f.t.Helper()
	base := gomod.Escape(module) + "/@v/" + gomod.Escape(version)
	inZip := mod
	if mod == noGoMod {
		inZip = goMod(module)
	} else {
		f.put(base+".mod", []byte(mod))
	}
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	for name, content := range map[string]string{"go.mod": inZip, "hello.go": "package hello\n\nconst Version = \"" + version + "\"\n"} {
		w, err := z.Create(module + "@" + version + "/" + name)
		if err != nil {
			f.t.Fatal(err)
		}
		_, _ = w.Write([]byte(content))
	}
	if err := z.Close(); err != nil {
		f.t.Fatal(err)
	}
	f.put(base+".zip", buf.Bytes(), zipHeaders...)
	f.age(module, version, days)
}

// age moves the stamps of a version (file rows and stored files) into the past.
func (f *fixture) age(module, version string, days int) {
	f.t.Helper()
	at := time.Now().Add(-time.Duration(days) * 24 * time.Hour)
	ctx := context.Background()
	for _, sql := range []string{
		`UPDATE stored_file SET stored_at = $1, accessed_at = NULL WHERE path IN (SELECT path FROM gomod_file WHERE module_path = $2 AND version = $3)`,
		`UPDATE gomod_file SET created_at = $1 WHERE module_path = $2 AND version = $3`,
	} {
		if _, err := f.env.Pool.Exec(ctx, sql, at, module, version); err != nil {
			f.t.Fatal(err)
		}
	}
}

// plan is what the engine decides with this adapter's facts, at the shipped
// window of zero.
func (f *fixture) plan(p *pins.Pins) engine.Plan {
	f.t.Helper()
	ctx := context.Background()
	candidates, err := f.a.Enumerate(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	pinned, err := f.a.PinnedBy(ctx, candidates, p)
	if err != nil {
		f.t.Fatal(err)
	}
	return engine.OwnPlan(f.a.Less, candidates, 0, time.Now(), engine.Keeps(pinned, p), nil)
}

func (f *fixture) apply(plan engine.Plan, grace engine.Grace) engine.Applied {
	f.t.Helper()
	applied, err := f.a.Delete(context.Background(), plan, grace)
	if err != nil {
		f.t.Fatal(err)
	}
	return applied
}

// stored returns the volume paths of a version's files, by the rows.
func (f *fixture) stored(module, version string) []string {
	f.t.Helper()
	versions, err := gomod.ListVersions(context.Background(), f.env.Pool, repo)
	if err != nil {
		f.t.Fatal(err)
	}
	var paths []string
	for _, v := range versions {
		if v.Module == module && v.Version == version {
			for _, file := range v.Files {
				paths = append(paths, file.Path)
			}
		}
	}
	return paths
}

func (f *fixture) onDisk(path string) bool {
	_, err := os.Stat(filepath.Join(f.env.Data, path))
	return err == nil
}

func (f *fixture) count(sql string, args ...any) (n int) {
	f.t.Helper()
	if err := f.env.Pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func goPins(identities ...string) *pins.Pins {
	p := pins.None()
	for _, identity := range identities {
		p.GoDependencies.Add(identity)
	}
	return p
}

func dead(plan engine.Plan) []string {
	out := []string{}
	for _, d := range plan.Dead {
		out = append(out, d.Identity.Identity)
	}
	return out
}

func identities(list []engine.Identity) []string {
	out := []string{}
	for _, i := range list {
		out = append(out, i.Identity)
	}
	return out
}

func ruleFor(t *testing.T, plan engine.Plan, identity string) string {
	t.Helper()
	for _, k := range plan.Kept {
		if k.Identity == identity {
			return k.Rule
		}
	}
	t.Fatalf("%s is not kept: dead %v", identity, dead(plan))
	return ""
}

func wantDead(t *testing.T, plan engine.Plan, want ...string) {
	t.Helper()
	if want == nil {
		want = []string{}
	}
	if got := dead(plan); !reflect.DeepEqual(got, want) {
		t.Fatalf("dead = %v, want %v (kept %v)", got, want, plan.Kept)
	}
}

// nothingYoung is a grace window that withholds nothing published before now.
func nothingYoung() engine.Grace { return engine.GraceAt(time.Now(), 0) }

func TestNames(t *testing.T) {
	a := New(nil, settings.Settings{})
	if Strategy != "GoModulesGcStrategy" || a.Type() != repositories.GoModules || !strings.HasPrefix(Note, "go-modules collects a published version only when") {
		t.Errorf("strategy %q, type %v", Strategy, a.Type())
	}
	want := "go collects nothing this run: the keep closure could not be completed at m@v1.0.0 \u2014 it has no stored go.mod. A partial closure is never a deletion, so every go identity is kept"
	if got := FailClosed("m@v1.0.0", "it has no stored go.mod"); got != want {
		t.Errorf("FailClosed = %q", got)
	}
	var _ engine.Warner = a
	var _ engine.Prober = a
}

// GoModulesGcAdapterTest.theNewestTwoReleasesStayAndTheOlderOneGoesWithItsContentHash,
// and the end-to-end proof: published through the real routes, planned,
// deleted, then checked on disk and in the rows.
func TestNewestTwoReleasesStayAndTheOlderOneGoesWithItsContentHash(t *testing.T) {
	f := start(t)
	ctx := context.Background()
	hash := "v1:sha256:" + strings.Repeat("a", 64)
	f.publish(lib, "v0.20260101.1", goMod(lib), 400, contenthash.Header, hash)
	f.publish(lib, "v0.20260201.1", goMod(lib), 300, contenthash.Header, hash)
	f.publish(lib, "v0.20260301.1", goMod(lib), 200)
	if _, found, _ := contenthash.Lookup(ctx, f.env.Pool, repo, contenthash.Go, lib, "v0.20260101.1"); !found {
		t.Fatal("the content hash was not recorded")
	}

	plan := f.plan(pins.None())
	wantDead(t, plan, lib+"@v0.20260101.1")
	if plan.Dead[0].Rule != "superseded and unaccessed for longer than P0D" || plan.Dead[0].Repository != repo {
		t.Errorf("dead = %+v", plan.Dead[0].Identity)
	}
	for _, version := range []string{"v0.20260201.1", "v0.20260301.1"} {
		if rule := ruleFor(t, plan, lib+"@"+version); rule != engine.KeptRelease {
			t.Errorf("%s kept by %q", version, rule)
		}
	}

	gone, kept := f.stored(lib, "v0.20260101.1"), f.stored(lib, "v0.20260201.1")
	if len(gone) != 2 || len(kept) != 2 {
		t.Fatalf("stored files: %v, %v", gone, kept)
	}
	applied := f.apply(plan, nothingYoung())
	if !reflect.DeepEqual(identities(applied.Deleted), []string{lib + "@v0.20260101.1"}) || len(applied.Withheld) != 0 || len(applied.Errors) != 0 || applied.AlreadyGone != 0 {
		t.Fatalf("applied = %+v", applied)
	}
	if len(applied.Freed) != 2 || !reflect.DeepEqual(applied.Freed, plan.Dead[0].Blobs) {
		t.Errorf("freed = %+v, want the two files of the plan %+v", applied.Freed, plan.Dead[0].Blobs)
	}
	// On disk: the dead version's files are gone, the others are there.
	for _, path := range gone {
		if f.onDisk(path) {
			t.Errorf("%s is still on the volume", path)
		}
	}
	for _, path := range kept {
		if !f.onDisk(path) {
			t.Errorf("%s of a kept version is gone", path)
		}
	}
	// In the rows: no file row, no stored_file row, no lock row, no content hash.
	if len(f.stored(lib, "v0.20260101.1")) != 0 {
		t.Error("file rows of the dead version remain")
	}
	if n := f.count(`SELECT count(*) FROM stored_file WHERE path = ANY($1)`, gone); n != 0 {
		t.Errorf("%d stored_file rows of the dead version remain", n)
	}
	if n := f.count(`SELECT count(*) FROM gomod_version WHERE module_path = $1 AND version = $2`, lib, "v0.20260101.1"); n != 0 {
		t.Error("the lock row stays; it goes with the files")
	}
	if _, found, _ := contenthash.Lookup(ctx, f.env.Pool, repo, contenthash.Go, lib, "v0.20260101.1"); found {
		t.Error("the content hash stays; it goes with the version")
	}
	if _, found, _ := contenthash.Lookup(ctx, f.env.Pool, repo, contenthash.Go, lib, "v0.20260201.1"); !found {
		t.Error("the content hash of a kept version is gone")
	}
	if n := f.count(`SELECT count(*) FROM gomod_version WHERE module_path = $1`, lib); n != 2 {
		t.Errorf("%d lock rows remain, want 2", n)
	}
	// Over the wire: the dead version is gone, the kept ones are served.
	base := gomod.Escape(lib) + "/@v/"
	if got := f.status(base + "v0.20260101.1.zip"); got != 404 {
		t.Errorf("the dead zip answers %d", got)
	}
	if got := f.status(base + "v0.20260201.1.zip"); got != 200 {
		t.Errorf("a kept zip answers %d", got)
	}
	// The next run finds nothing to do. There is no tombstone: the version
	// may be published again.
	wantDead(t, f.plan(pins.None()))
	f.publish(lib, "v0.20260101.1", goMod(lib), 0)
}

// GoModulesGcAdapterTest.aVersionAGoModOnMainRequiresIsKeptUnderMaintenancesSentence
func TestVersionAGoModOnMainRequiresIsKept(t *testing.T) {
	f := start(t)
	f.publish(lib, "v0.20260101.1", goMod(lib), 400)
	f.publish(lib, "v0.20260201.1", goMod(lib), 300)
	f.publish(lib, "v0.20260301.1", goMod(lib), 200)

	plan := f.plan(goPins(lib + "@v0.20260101.1"))
	wantDead(t, plan)
	if rule := ruleFor(t, plan, lib+"@v0.20260101.1"); rule != pins.ByManifest {
		t.Errorf("rule = %q", rule)
	}
	// The pin names the exact text: another version of the module is not pinned.
	wantDead(t, f.plan(goPins(lib+"@v0.20260101.2", lib)), lib+"@v0.20260101.1")
}

// GoModulesGcAdapterTest.whatAKeptVersionsGoModRequiresIsKeptWithIt
func TestWhatAKeptVersionsGoModRequiresIsKeptWithIt(t *testing.T) {
	f := start(t)
	f.publish(lib, "v0.20260101.1", goMod(lib), 400)
	f.publish(lib, "v0.20260201.1", goMod(lib), 300)
	f.publish(lib, "v0.20260301.1", goMod(lib), 200)
	wantDead(t, f.plan(pins.None()), lib+"@v0.20260101.1")

	f.publish(consumer, "v0.20260401.1", goMod(consumer, lib+" v0.20260101.1"), 100)
	plan := f.plan(pins.None())
	wantDead(t, plan)
	if rule := ruleFor(t, plan, lib+"@v0.20260101.1"); rule != "required by the go.mod of "+consumer+"@v0.20260401.1, which is kept" {
		t.Errorf("rule = %q", rule)
	}
	// Nothing is deleted, and the files stay.
	applied := f.apply(plan, nothingYoung())
	if len(applied.Deleted)+len(applied.Withheld)+len(applied.Errors) != 0 || len(f.stored(lib, "v0.20260101.1")) != 2 {
		t.Errorf("applied = %+v", applied)
	}
}

// The closure walks on from what it reached, and a pinned old version is a
// seed too (17.2.4, "Seeds").
func TestClosureFromAPinnedVersionAndOverTwoSteps(t *testing.T) {
	f := start(t)
	mid, low := "qits."+testkit.Domain+"/mid", "qits."+testkit.Domain+"/low"
	for i, version := range []string{"v0.20260101.1", "v0.20260201.1", "v0.20260301.1"} {
		f.publish(low, version, goMod(low), 400-i)
		f.publish(mid, version, goMod(mid, low+" "+version), 300-i)
		f.publish(consumer, version, goMod(consumer, mid+" "+version), 200-i)
	}
	first := "@v0.20260101.1"
	wantDead(t, f.plan(pins.None()), consumer+first, low+first, mid+first)

	plan := f.plan(goPins(consumer + first))
	wantDead(t, plan)
	for identity, rule := range map[string]string{
		consumer + first: pins.ByManifest,
		mid + first:      "required by the go.mod of " + consumer + first + ", which is kept",
		low + first:      "required by the go.mod of " + mid + first + ", which is kept",
	} {
		if got := ruleFor(t, plan, identity); got != rule {
			t.Errorf("%s: %q, want %q", identity, got, rule)
		}
	}
}

// GoModulesGcAdapterTest.aKeptVersionWithNoGoModKeepsEveryGoIdentity, and
// the other ways a closure cannot be completed. The broken go.mod may
// require an old version of another module, so nothing Go dies (qits-3560).
func TestIncompleteClosureKeepsEveryGoIdentity(t *testing.T) {
	newest := lib + "@v0.20260301.1"
	for name, c := range map[string]struct {
		newestMod string
		spoil     func(f *fixture, modPath string)
		reason    string
	}{
		"no stored go.mod": {newestMod: noGoMod, reason: "it has no stored go.mod"},
		"a go.mod that does not parse": {
			newestMod: "module " + lib + "\n\nrequire (\n\t" + lib + " v1.0 // indirect\n)\n",
			reason:    "its go.mod does not parse: line 4: 'v1.0' is not a canonical semantic version",
		},
		"a go.mod only Go's reader refuses": {
			newestMod: "module " + lib + "\n\ngo banana\n",
			reason:    "its go.mod does not parse: go.mod:3: invalid go version 'banana': must match format 1.23.0",
		},
		"a go.mod that is gone from the volume": {
			newestMod: goMod(lib),
			spoil: func(f *fixture, modPath string) {
				if err := os.Remove(filepath.Join(f.env.Data, modPath)); err != nil {
					f.t.Fatal(err)
				}
			},
			reason: "its go.mod could not be read: ",
		},
		"a go.mod over 16 MiB": {
			newestMod: goMod(lib),
			spoil: func(f *fixture, modPath string) {
				big := append([]byte(goMod(lib)), bytes.Repeat([]byte("// padding\n"), MaxGoModBytes/11+1)...)
				if err := os.WriteFile(filepath.Join(f.env.Data, modPath), big, 0o644); err != nil {
					f.t.Fatal(err)
				}
			},
			reason: "its go.mod could not be read: blob ",
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := start(t)
			f.publish(lib, "v0.20260101.1", goMod(lib), 400)
			f.publish(lib, "v0.20260201.1", goMod(lib), 300)
			f.publish(lib, "v0.20260301.1", c.newestMod, 200)
			f.publish(lib, "v0.20260301.1-rc.1", goMod(lib), 250)
			for i, version := range []string{"v0.20260101.1", "v0.20260201.1", "v0.20260301.1"} {
				f.publish(consumer, version, goMod(consumer), 400-i)
			}
			if c.spoil != nil {
				for _, path := range f.stored(lib, "v0.20260301.1") {
					if strings.HasSuffix(path, ".mod") {
						c.spoil(f, path)
					}
				}
			}

			plan := f.plan(goPins(lib + "@v0.20260301.1-rc.1"))
			wantDead(t, plan) // a partial closure is never a deletion
			rule := ruleFor(t, plan, lib+"@v0.20260101.1")
			start := "go collects nothing this run: the keep closure could not be completed at " + newest + " \u2014 " + c.reason
			end := ". A partial closure is never a deletion, so every go identity is kept"
			if !strings.HasPrefix(rule, start) || !strings.HasSuffix(rule, end) {
				t.Errorf("rule = %q\nwant %q ... %q", rule, start, end)
			}
			if strings.HasSuffix(c.reason, " ") == (rule == start+end) {
				t.Errorf("rule = %q", rule)
			}
			if strings.Contains(c.reason, "blob ") && !strings.HasSuffix(rule, " is larger than 16777216 bytes"+end) {
				t.Errorf("rule = %q", rule)
			}
			// Every identity has the sentence, also the newest two; a pinned
			// one keeps the pin's sentence.
			if got := ruleFor(t, plan, newest); got != rule {
				t.Errorf("the newest release: %q", got)
			}
			if got := ruleFor(t, plan, lib+"@v0.20260301.1-rc.1"); got != pins.ByManifest {
				t.Errorf("the pinned version: %q", got)
			}
			if got := ruleFor(t, plan, consumer+"@v0.20260101.1"); got != rule {
				t.Errorf("an old release of another module: %q", got)
			}
			warnings := f.a.Warnings()
			if len(warnings) != 1 {
				t.Fatalf("warnings %+v", warnings)
			}
			w := warnings[0]
			if w.Type != "go-modules" || w.Repository != repo || w.Identity != newest ||
				!strings.HasPrefix(w.Problem, c.reason) || w.Action != engine.KeptWholeType("go-modules") {
				t.Errorf("warning %+v", w)
			}
		})
	}
}

// qits-3560: a version no rule keeps is never walked. A broken go.mod there
// is collected as dead, and the probe names it.
func TestAnUnkeptBrokenVersionIsCollectedWithAWarning(t *testing.T) {
	f := start(t)
	f.publish(lib, "v0.20260101.1", goMod(lib), 400)
	f.publish(lib, "v0.20260201.1", goMod(lib), 300)
	f.publish(lib, "v0.20260301.1", goMod(lib), 200)
	for _, path := range f.stored(lib, "v0.20260101.1") {
		if strings.HasSuffix(path, ".mod") {
			if err := os.Remove(filepath.Join(f.env.Data, path)); err != nil {
				t.Fatal(err)
			}
		}
	}
	plan := f.plan(pins.None())
	wantDead(t, plan, lib+"@v0.20260101.1")
	if w := f.a.Warnings(); len(w) != 0 {
		t.Errorf("warnings %+v", w)
	}
	probed := f.a.Probe(context.Background(), plan.Dead)
	if len(probed) != 1 || probed[0].Identity != lib+"@v0.20260101.1" || probed[0].Repository != repo ||
		!strings.HasPrefix(probed[0].Problem, "its go.mod could not be read: ") || probed[0].Action != engine.CollectedBroken {
		t.Errorf("probed %+v", probed)
	}
}

// GoModulesGcAdapterTest.aPreReleaseSpendsNoBeltSlot
func TestPreReleaseSpendsNoBeltSlot(t *testing.T) {
	f := start(t)
	f.publish(lib, "v0.20260101.1", goMod(lib), 400)
	f.publish(lib, "v0.20260201.1", goMod(lib), 300)
	f.publish(lib, "v0.20260301.1-rc.1", goMod(lib), 200)
	wantDead(t, f.plan(pins.None()), lib+"@v0.20260301.1-rc.1")
}

// A pinned digest keeps the version that holds those bytes (the engine's
// floor, joined by engine.Keeps), and two modules do not share a belt.
func TestDigestPinAndBeltPerModule(t *testing.T) {
	f := start(t)
	f.publish(lib, "v0.20260101.1", goMod(lib), 400)
	f.publish(lib, "v0.20260201.1", goMod(lib), 300)
	f.publish(lib, "v0.20260301.1", goMod(lib), 200)
	f.publish(consumer, "v0.20250101.1", goMod(consumer), 500)
	plan := f.plan(pins.None())
	wantDead(t, plan, lib+"@v0.20260101.1")
	if rule := ruleFor(t, plan, consumer+"@v0.20250101.1"); rule != engine.KeptRelease {
		t.Errorf("the other module's only release: %q", rule)
	}

	p := pins.None()
	for _, b := range plan.Dead[0].Blobs {
		if strings.HasSuffix(b.Key, ".zip") {
			p.Blobs.Add(b.ID)
		}
	}
	plan = f.plan(p)
	wantDead(t, plan)
	if rule := ruleFor(t, plan, lib+"@v0.20260101.1"); rule != pins.ByCI {
		t.Errorf("rule = %q", rule)
	}
}

// The facts of an identity, as GoModulesGcAdapter.Unit.candidate builds them.
func TestEnumerate(t *testing.T) {
	f := start(t)
	ctx := context.Background()
	f.publish(lib, "v0.20260101.1", goMod(lib), 400)
	f.publish(lib, "v0.20260201.1-rc.1", noGoMod, 300)
	read := time.Now().Add(-time.Hour).Truncate(time.Microsecond)
	if _, err := f.env.Pool.Exec(ctx, `UPDATE stored_file SET accessed_at = $1 WHERE path LIKE '%v0.20260101.1.mod'`, read); err != nil {
		t.Fatal(err)
	}
	candidates, err := f.a.Enumerate(ctx)
	if err != nil || len(candidates) != 2 {
		t.Fatalf("candidates = %+v, %v", candidates, err)
	}
	c := candidates[0]
	if c.Repository != repo || c.Identity != lib+"@v0.20260101.1" || c.Group != repo+"/"+lib || !c.Released || len(c.Blobs) != 2 {
		t.Errorf("candidate = %+v", c)
	}
	if !c.LastAccessAt.Equal(read) || time.Since(c.StampedAt) < 399*24*time.Hour || c.StampedAt.IsZero() {
		t.Errorf("last access %v (want %v), stamped %v", c.LastAccessAt, read, c.StampedAt)
	}
	for _, b := range c.Blobs {
		if !strings.HasPrefix(b.Key, "file:go/"+repo+"/") || len(b.ID) != 64 || b.Size == 0 || time.Since(b.StoredAt) < 399*24*time.Hour {
			t.Errorf("blob = %+v", b)
		}
		if !f.onDisk(strings.TrimPrefix(b.Key, "file:")) {
			t.Errorf("%s is not a file on the volume", b.Key)
		}
	}
	// A version without its .mod is a candidate too, and a pre-release is no release.
	c = candidates[1]
	if c.Identity != lib+"@v0.20260201.1-rc.1" || c.Released || len(c.Blobs) != 1 || !c.LastAccessAt.Equal(c.StampedAt) {
		t.Errorf("candidate = %+v", c)
	}
}

func TestReleasedAndOrder(t *testing.T) {
	for version, want := range map[string]bool{
		"v0.20260101.1": true, "v1.2.3": true, "v2.0.0+incompatible": true,
		"v1.2.3-rc.1": false, "v0.0.0-20191109021931-daa7c04131f5": false, "v1.2.4-0.20191109021931-daa7c04131f5": false,
		"v1.2": false, "1.2.3": false, "v01.2.3": false, "master": false, "v1.2.3+meta": false, "": false,
		"v1.2." + strings.Repeat("9", 130): false,
	} {
		if got := Released(version); got != want {
			t.Errorf("Released(%q) = %v", version, got)
		}
	}
	// GoModulesGcAdapter.byAge: oldest first. What does not parse is below
	// everything that does; +incompatible plays no part; ties go by identity.
	a := New(nil, settings.Settings{})
	order := []string{
		"m@!", "m@master", "m@v1", "m@v0.9.0", "m@v0.20260101.1", "m@v0.20260101.2", "m@v0.20260102.1",
		"m@v1.0.0-alpha", "m@v1.0.0-alpha.1", "m@v1.0.0-rc.1", "m@v1.0.0", "m@v2.0.0", "m@v2.0.0+incompatible", "m@v10.0.0",
		"n@v10.0.0",
	}
	for i := range order {
		for j := range order {
			x, y := engine.Candidate{Identity: order[i]}, engine.Candidate{Identity: order[j]}
			if got := a.Less(x, y); got != (i < j) {
				t.Errorf("Less(%s, %s) = %v", order[i], order[j], got)
			}
		}
	}
	// The version is what follows the last "@".
	if versionOf("a@b@v1.0.0") != "v1.0.0" {
		t.Error("versionOf")
	}
}

// The grace window withholds a young version whole: no file and no row of
// it goes, and the rest of the plan is deleted.
func TestGraceWithholdsAYoungVersionWhole(t *testing.T) {
	f := start(t)
	f.publish(lib, "v0.20260101.1", goMod(lib), 400)
	f.publish(lib, "v0.20260102.1", goMod(lib), 400)
	f.publish(lib, "v0.20260103.1", goMod(lib), 400)
	f.publish(lib, "v0.20260201.1", goMod(lib), 300)
	f.publish(lib, "v0.20260301.1", goMod(lib), 200)
	ctx := context.Background()
	// One version has a young row stamp and old bytes: a publish over bytes
	// that were there. One has old stamps and one young file.
	if _, err := f.env.Pool.Exec(ctx, `UPDATE gomod_file SET created_at = now() - interval '1 hour' WHERE version = 'v0.20260101.1' AND kind = 'mod'`); err != nil {
		t.Fatal(err)
	}
	plan := f.plan(pins.None())
	wantDead(t, plan, lib+"@v0.20260101.1", lib+"@v0.20260102.1", lib+"@v0.20260103.1")
	// The file turns young after the plan: the delete reads the stamps again.
	if _, err := f.env.Pool.Exec(ctx, `UPDATE stored_file SET stored_at = now() - interval '1 hour' WHERE path LIKE '%v0.20260102.1.zip'`); err != nil {
		t.Fatal(err)
	}
	young := append(f.stored(lib, "v0.20260101.1"), f.stored(lib, "v0.20260102.1")...)

	applied := f.apply(plan, engine.GraceAt(time.Now(), settings.DefaultGrace))
	if !reflect.DeepEqual(identities(applied.Withheld), []string{lib + "@v0.20260101.1", lib + "@v0.20260102.1"}) ||
		!reflect.DeepEqual(identities(applied.Deleted), []string{lib + "@v0.20260103.1"}) || len(applied.Errors) != 0 || len(applied.Freed) != 2 {
		t.Fatalf("applied = %+v", applied)
	}
	if len(young) != 4 {
		t.Fatalf("young files: %v", young)
	}
	for _, path := range young {
		if !f.onDisk(path) {
			t.Errorf("%s of a withheld version is gone", path)
		}
	}
	if n := f.count(`SELECT count(*) FROM stored_file WHERE path = ANY($1)`, young); n != 4 {
		t.Errorf("%d stored_file rows of the withheld versions, want 4", n)
	}
	if n := f.count(`SELECT count(*) FROM gomod_version WHERE module_path = $1`, lib); n != 4 {
		t.Errorf("%d lock rows, want 4", n)
	}
	// A later run, past the window, takes them.
	applied = f.apply(plan, nothingYoung())
	if len(applied.Deleted) != 2 || len(applied.Errors) != 1 || applied.AlreadyGone != 1 {
		t.Errorf("the later run: %+v", applied)
	}
}

// A version that went between the plan and the delete is one error line;
// the rest of the plan is deleted.
func TestVersionThatVanishedIsAnErrorLine(t *testing.T) {
	f := start(t)
	f.publish(lib, "v0.20260101.1", goMod(lib), 400)
	f.publish(lib, "v0.20260102.1", goMod(lib), 400)
	f.publish(lib, "v0.20260201.1", goMod(lib), 300)
	f.publish(lib, "v0.20260301.1", goMod(lib), 200)
	plan := f.plan(pins.None())
	wantDead(t, plan, lib+"@v0.20260101.1", lib+"@v0.20260102.1")
	if err := gomod.DeleteVersion(context.Background(), f.env.Deps, repo, lib, "v0.20260101.1"); err != nil {
		t.Fatal(err)
	}

	applied := f.apply(plan, nothingYoung())
	want := []string{lib + "@v0.20260101.1: no such go version \u2014 the store moved since planning"}
	if !reflect.DeepEqual(applied.Errors, want) || applied.AlreadyGone != 1 ||
		!reflect.DeepEqual(identities(applied.Deleted), []string{lib + "@v0.20260102.1"}) || len(applied.Withheld) != 0 {
		t.Errorf("applied = %+v", applied)
	}
	if len(f.stored(lib, "v0.20260102.1")) != 0 || len(f.stored(lib, "v0.20260201.1")) != 2 {
		t.Error("the wrong versions are stored")
	}
	// The sentence of a version that goes after the delete's own read.
	if got := goneAtDelete(lib, "v1.0.0"); got != "no such go version "+lib+"@v1.0.0 to collect \u2014 the store moved since the plan was computed" {
		t.Errorf("goneAtDelete = %q", got)
	}
}

// The last check runs under the version's lock (gomod.DeleteVersionIf): a
// refusal there deletes nothing, and a version that has only its lock row
// reads as gone.
func TestDeleteVersionIf(t *testing.T) {
	f := start(t)
	ctx := context.Background()
	f.publish(lib, "v0.20260101.1", goMod(lib), 400)
	var seen gomod.StoredVersion
	err := gomod.DeleteVersionIf(ctx, f.env.Deps, repo, lib, "v0.20260101.1", func(v gomod.StoredVersion) error { seen = v; return errYoung })
	if err != errYoung || len(seen.Files) != 2 || seen.Module != lib || seen.StampedAt().IsZero() || seen.Files[0].StoredAt.IsZero() || len(f.stored(lib, "v0.20260101.1")) != 2 {
		t.Fatalf("a refused delete: %v, saw %+v", err, seen)
	}
	for _, path := range f.stored(lib, "v0.20260101.1") {
		if !f.onDisk(path) {
			t.Errorf("%s went with a refused delete", path)
		}
	}
	if err := gomod.DeleteVersionIf(ctx, f.env.Deps, repo, lib, "v9.9.9", func(gomod.StoredVersion) error { return nil }); err != gomod.ErrNoSuchVersion {
		t.Errorf("an unknown version: %v", err)
	}
	// Only the lock row is left: the adapter's check answers "gone".
	if _, err := f.env.Pool.Exec(ctx, `DELETE FROM stored_file WHERE path IN (SELECT path FROM gomod_file)`); err != nil {
		t.Fatal(err)
	}
	err = gomod.DeleteVersionIf(ctx, f.env.Deps, repo, lib, "v0.20260101.1", func(v gomod.StoredVersion) error {
		if len(v.Files) == 0 {
			return errGone
		}
		return nil
	})
	if err != errGone {
		t.Errorf("a version with only its lock row: %v", err)
	}
}

// Delete is called on every sweep, also with nothing dead.
func TestDeleteWithNothingDead(t *testing.T) {
	f := start(t)
	applied := f.apply(engine.NothingDies(), nothingYoung())
	if applied.Deleted == nil || applied.Withheld == nil || applied.Errors == nil || len(applied.Deleted)+len(applied.Withheld)+len(applied.Errors)+len(applied.Freed) != 0 {
		t.Errorf("applied = %+v", applied)
	}
	wantDead(t, f.plan(pins.None()))
}
