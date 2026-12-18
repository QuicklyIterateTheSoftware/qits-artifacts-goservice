package apkgc

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/apk"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/pins"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/settings"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const (
	repo = apk.Repository
	app1 = "qits-landing-kotlinapp"
	app2 = "another-app"
)

const never = -1

type fixture struct {
	t   *testing.T
	env *testkit.Env
	ci  string
	a   *Adapter
}

func start(t *testing.T) *fixture {
	t.Helper()
	env := testkit.Start(t, testkit.Options{Families: []app.Family{repositories.Family(), apk.Family()}})
	return &fixture{t, env, env.Idp.CIRun(t), New(env.Deps, settings.Defaults(testkit.Domain))}
}

// publish publishes one version through the real route, then sets the times
// no route can set: published and stored publishedDays ago, last read
// accessedDays ago (never: not read).
func (f *fixture) publish(name, version string, publishedDays, accessedDays int) {
	f.t.Helper()
	req, err := http.NewRequest("PUT", f.env.URL+apk.Mount+"/"+name+"/"+version, bytes.NewReader([]byte("apk "+name+" "+version)))
	if err != nil {
		f.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+f.ci)
	req.Header.Set(apk.HeaderVersionCode, "1")
	req.Header.Set(apk.HeaderCertificate, strings.Repeat("a", 64))
	if res, out := f.env.Do(f.t, req); res.StatusCode != 201 {
		f.t.Fatalf("publish %s@%s: %d %s", name, version, res.StatusCode, out)
	}
	ctx := context.Background()
	ago := func(days int) time.Time { return time.Now().Add(-time.Duration(days) * 24 * time.Hour) }
	var accessed *time.Time
	if accessedDays != never {
		at := ago(accessedDays)
		accessed = &at
	}
	if _, err := f.env.Pool.Exec(ctx, `UPDATE apk_file SET published_at = $1, accessed_at = $2 WHERE name = $3 AND version = $4`,
		ago(publishedDays), accessed, name, version); err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.env.Pool.Exec(ctx, `UPDATE stored_file SET stored_at = $1 WHERE path = (SELECT path FROM apk_file WHERE name = $2 AND version = $3)`,
		ago(publishedDays), name, version); err != nil {
		f.t.Fatal(err)
	}
}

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
	return engine.OwnPlan(f.a.Less, candidates, 0, time.Now(), pinned, nil)
}

func pinning(identities ...string) *pins.Pins {
	p := pins.None()
	for _, identity := range identities {
		p.ApkDependencies.Add(identity)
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

func TestPlans(t *testing.T) {
	type row struct {
		name, version           string
		publishedDays, accessed int
	}
	for _, c := range []struct {
		name     string
		rows     []row
		pins     *pins.Pins
		wantDead []string
		wantKept map[string]string
	}{
		{
			name: "the newest two by publish time stay, the older ones go",
			// "9.0" is the oldest publish, although it sorts last as text.
			rows: []row{{app1, "9.0", 400, never}, {app1, "2026.1218.1", 100, never}, {app1, "2026.1217.1", 200, never}, {app1, "2026.1216.1", 300, 1}},
			pins: pins.None(), wantDead: []string{app1 + "@2026.1216.1", app1 + "@9.0"},
			wantKept: map[string]string{app1 + "@2026.1218.1": engine.KeptRelease, app1 + "@2026.1217.1": engine.KeptRelease},
		},
		{
			name: "a maintenance pin under apk keeps an old version",
			rows: []row{{app1, "1.0", 400, never}, {app1, "2.0", 300, never}, {app1, "3.0", 200, never}},
			pins: pinning(app1 + "@1.0"), wantDead: []string{},
			wantKept: map[string]string{app1 + "@1.0": pins.ByManifest, app1 + "@3.0": engine.KeptRelease},
		},
		{
			name: "a pin of one package says nothing about another's identical version",
			rows: []row{{app1, "1.0", 400, never}, {app1, "2.0", 300, never}, {app1, "3.0", 200, never}},
			pins: pinning(app2 + "@1.0"), wantDead: []string{app1 + "@1.0"},
		},
		{
			name: "each package keeps its own newest two",
			rows: []row{{app1, "1.0", 400, never}, {app1, "2.0", 300, never}, {app2, "0.1", 600, never}},
			pins: pins.None(), wantDead: []string{},
			wantKept: map[string]string{app2 + "@0.1": engine.KeptRelease},
		},
		{name: "an empty repository plans nothing", pins: pins.None(), wantDead: []string{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := start(t)
			for _, r := range c.rows {
				f.publish(r.name, r.version, r.publishedDays, r.accessed)
			}
			plan := f.plan(c.pins)
			got := dead(plan)
			want := append([]string{}, c.wantDead...)
			sort.Strings(got)
			sort.Strings(want)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("dead = %v, want %v (kept %v)", got, want, plan.Kept)
			}
			if len(plan.Dead)+len(plan.Kept) != len(c.rows) {
				t.Errorf("%d dead and %d kept of %d rows", len(plan.Dead), len(plan.Kept), len(c.rows))
			}
			kept := map[string]string{}
			for _, k := range plan.Kept {
				kept[k.Identity] = k.Rule
			}
			for identity, rule := range c.wantKept {
				if kept[identity] != rule {
					t.Errorf("%s kept by %q, want %q", identity, kept[identity], rule)
				}
			}
			for _, d := range plan.Dead {
				if d.Repository != repo || d.Rule != "superseded and unaccessed for longer than P0D" || len(d.Blobs) != 1 {
					t.Errorf("dead = %+v", d)
				}
			}
		})
	}
}

func TestNames(t *testing.T) {
	a := New(nil, settings.Settings{})
	if Strategy != "ApkPackagesGcStrategy" || Note != "" || a.Type() != repositories.APKPackages {
		t.Errorf("strategy %q, note %q, type %v", Strategy, Note, a.Type())
	}
	if s := settings.Defaults("x").Types["apk-packages"]; s.Strategy != settings.Own || s.Window == nil || *s.Window != 0 {
		t.Errorf("the default of apk-packages: %+v", s)
	}
}

// Delete removes the dead versions whole, withholds a young one, and counts
// a version that went since the plan.
func TestDelete(t *testing.T) {
	f := start(t)
	ctx := context.Background()
	f.publish(app1, "1.0", 400, never)
	f.publish(app1, "2.0", 300, never)
	f.publish(app1, "3.0", 200, never)
	f.publish(app1, "4.0", 100, never)
	plan := f.plan(pins.None())
	if got := dead(plan); len(got) != 2 {
		t.Fatalf("dead = %v", got)
	}
	old, _, _ := apk.Find(ctx, f.env.Pool, repo, app1, "1.0")

	// A grace window that reaches back past 2.0's publish withholds 2.0 only.
	grace := engine.GraceAt(time.Now(), 350*24*time.Hour)
	applied, err := f.a.Delete(ctx, plan, grace)
	if err != nil {
		t.Fatal(err)
	}
	if len(applied.Deleted) != 1 || applied.Deleted[0].Identity != app1+"@1.0" || len(applied.Withheld) != 1 ||
		applied.Withheld[0].Identity != app1+"@2.0" || len(applied.Freed) != 1 || len(applied.Errors) != 0 {
		t.Fatalf("applied = %+v", applied)
	}
	if _, ok, _ := apk.Find(ctx, f.env.Pool, repo, app1, "1.0"); ok {
		t.Error("1.0 is still there")
	}
	if _, err := os.Stat(filepath.Join(f.env.Data, old.Path)); !os.IsNotExist(err) {
		t.Errorf("the file of 1.0: %v", err)
	}
	for _, v := range []string{"2.0", "3.0", "4.0"} {
		if _, ok, _ := apk.Find(ctx, f.env.Pool, repo, app1, v); !ok {
			t.Errorf("%s is gone", v)
		}
	}

	// The same plan again: 1.0 is gone since.
	applied, err = f.a.Delete(ctx, plan, engine.GraceAt(time.Now(), 0))
	if err != nil {
		t.Fatal(err)
	}
	if applied.AlreadyGone != 1 || len(applied.Deleted) != 1 || applied.Deleted[0].Identity != app1+"@2.0" {
		t.Fatalf("applied again = %+v", applied)
	}
}
