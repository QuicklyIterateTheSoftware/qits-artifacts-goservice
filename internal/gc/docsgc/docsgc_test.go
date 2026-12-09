package docsgc_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/docs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/docsgc"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/pins"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/settings"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const (
	repo = "docs"
	site = "@userflows/qits-githost"
)

var (
	shaA = strings.Repeat("a", 40)
	shaB = strings.Repeat("b", 40)
	shaZ = strings.Repeat("z", 40)
)

// fixture is the service with the docs family, and the adapter of one run.
type fixture struct {
	t   *testing.T
	env *testkit.Env
	ci  string
	a   *docsgc.Adapter
}

func start(t *testing.T) *fixture {
	t.Helper()
	env := testkit.Start(t, testkit.Options{Families: []app.Family{repositories.Family(), docs.Family()}})
	return &fixture{t: t, env: env, ci: env.Idp.CIRun(t), a: docsgc.New(env.Deps, settings.Defaults("example.test"))}
}

// bundle is a .tar.gz of the files, in path order.
func bundle(t *testing.T, files map[string]string) []byte {
	t.Helper()
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for _, name := range names {
		if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(files[name]))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(files[name])); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// publish publishes one version through the real route as a CI run, then
// sets its publish time and the age of its files with SQL: no route can
// publish in the past. meta are X-Artifacts-Meta-* values.
func (f *fixture) publish(name, version string, daysAgo int, meta map[string]string) {
	f.t.Helper()
	body := bundle(f.t, map[string]string{
		"index.html":     "<h1>" + name + " " + version + "</h1>",
		"assets/app.css": "body{} /* " + name + "@" + version + " */",
		"font.woff":      "the same font in every version",
	})
	req, err := http.NewRequest("PUT", f.env.URL+docs.Mount+"/"+repo+"/"+name+"/-/"+version, bytes.NewReader(body))
	if err != nil {
		f.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+f.ci)
	req.Header.Set("Content-Type", "application/gzip")
	for k, v := range meta {
		req.Header.Set("X-Artifacts-Meta-"+k, v)
	}
	if res, out := f.env.Do(f.t, req); res.StatusCode != 201 {
		f.t.Fatalf("publish %s@%s: %d %s", name, version, res.StatusCode, out)
	}
	f.age(name, version, daysAgo)
}

// age moves a version's publish time, its arrival and its files' arrival
// into the past.
func (f *fixture) age(name, version string, daysAgo int) {
	f.t.Helper()
	at := time.Now().Add(-time.Duration(daysAgo) * 24 * time.Hour)
	f.exec(`UPDATE docs_site SET published_at = $1, stored_at = $1 WHERE repository = $2 AND name = $3 AND version = $4`, at, repo, name, version)
	f.exec(`UPDATE stored_file SET stored_at = $1 WHERE path LIKE $2`, at, "docs/"+repo+"/"+name+"/-/"+version+"/%")
}

func (f *fixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.env.Pool.Exec(context.Background(), sql, args...); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) count(sql string, args ...any) (n int) {
	f.t.Helper()
	if err := f.env.Pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func (f *fixture) enumerate() []engine.Candidate {
	f.t.Helper()
	candidates, err := f.a.Enumerate(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	return candidates
}

// plan is what the GC does for the type: enumerate, the type's keeps with
// the digest floor, the one rule. The window is zero, as shipped.
func (f *fixture) plan(p *pins.Pins) engine.Plan {
	f.t.Helper()
	candidates := f.enumerate()
	pinned, err := f.a.PinnedBy(context.Background(), candidates, p)
	if err != nil {
		f.t.Fatal(err)
	}
	return engine.OwnPlan(f.a.Less, candidates, 0, time.Now(), engine.Keeps(pinned, p), nil)
}

func (f *fixture) delete(plan engine.Plan, grace engine.Grace) engine.Applied {
	f.t.Helper()
	applied, err := f.a.Delete(context.Background(), plan, grace)
	if err != nil {
		f.t.Fatal(err)
	}
	return applied
}

// stored reports what is left of a version: its row, its file rows, and its
// directory on the volume.
func (f *fixture) stored(name, version string) (row bool, fileRows int, onDisk bool) {
	f.t.Helper()
	row = f.count(`SELECT count(*) FROM docs_site WHERE repository = $1 AND name = $2 AND version = $3`, repo, name, version) == 1
	fileRows = f.count(`SELECT count(*) FROM docs_file WHERE repository = $1 AND name = $2 AND version = $3`, repo, name, version) +
		f.count(`SELECT count(*) FROM stored_file WHERE path LIKE $1`, "docs/"+repo+"/"+name+"/-/"+version+"/%")
	_, err := os.Stat(filepath.Join(f.env.Data, "docs", repo, filepath.FromSlash(name), "-", version, "index.html"))
	return row, fileRows, err == nil
}

func (f *fixture) wantGone(name, version string) {
	f.t.Helper()
	if row, fileRows, onDisk := f.stored(name, version); row || fileRows != 0 || onDisk {
		f.t.Errorf("%s@%s is not gone whole: row %v, file rows %d, on disk %v", name, version, row, fileRows, onDisk)
	}
}

func (f *fixture) wantWhole(name, version string) {
	f.t.Helper()
	if row, fileRows, onDisk := f.stored(name, version); !row || fileRows != 6 || !onDisk {
		f.t.Errorf("%s@%s is not whole: row %v, file rows %d (want 6), on disk %v", name, version, row, fileRows, onDisk)
	}
}

// nothingYoung is a grace window that holds nothing (Graces.nothingYoung).
func nothingYoung() engine.Grace { return engine.Grace{StartsAt: time.Now().Add(time.Hour)} }

func identities[T any](list []T, of func(T) engine.Identity) []string {
	out := make([]string, 0, len(list))
	for _, item := range list {
		out = append(out, of(item).Identity)
	}
	return out
}

func deadOf(plan engine.Plan) []string {
	return identities(plan.Dead, func(d engine.Dead) engine.Identity { return d.Identity })
}

func named(list []engine.Identity) []string {
	return identities(list, func(i engine.Identity) engine.Identity { return i })
}

func ruleFor(t *testing.T, kept []engine.Identity, identity string) string {
	t.Helper()
	for _, k := range kept {
		if k.Identity == identity {
			return k.Rule
		}
	}
	t.Errorf("not kept at all: %s", identity)
	return ""
}

func same(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestWireNames(t *testing.T) {
	if docsgc.Strategy != "DocsGcStrategy" || docsgc.Note != "" || docsgc.ChangelogScope != "@changelog/" {
		t.Errorf("the wire names moved: %q %q %q", docsgc.Strategy, docsgc.Note, docsgc.ChangelogScope)
	}
}

// version is one published version of a plan case.
type version struct {
	site, version string
	daysAgo       int
}

// TestPlans ports the plan cases of DocsGcAdapterTest.
func TestPlans(t *testing.T) {
	other := "@userflows/qits-artifacts"
	for _, c := range []struct {
		name     string
		versions []version
		dead     []string
		// kept: identity -> rule; every kept identity is listed.
		kept map[string]string
	}{
		{
			// DocsGcAdapterTest.theBeltKeepsCalverReleasesAndAShaBundleHasNoKeepLeftAtAll:
			// the newest two calver versions stay, the third goes, and a sha
			// version has no keep at all, also one published yesterday.
			name: "the newest two calver versions stay and a sha version has no keep",
			versions: []version{
				{site, "2026.601.10", 400}, {site, "2026.701.20", 300}, {site, "2026.801.30", 200},
				{site, shaA, 100}, {site, shaB, 1},
			},
			dead: []string{site + "@2026.601.10", site + "@" + shaA, site + "@" + shaB},
			kept: map[string]string{site + "@2026.701.20": engine.KeptRelease, site + "@2026.801.30": engine.KeptRelease},
		},
		{
			// DocsGcAdapterTest.twoSitesDoNotSpendEachOthersBeltSlots: a site
			// with one old release keeps it although the other site
			// published three since.
			name: "two sites do not use each other's places",
			versions: []version{
				{site, "2026.601.10", 400},
				{other, "2026.701.20", 300}, {other, "2026.801.30", 200}, {other, "2026.815.40", 150},
			},
			dead: []string{other + "@2026.701.20"},
			kept: map[string]string{
				site + "@2026.601.10": engine.KeptRelease, other + "@2026.801.30": engine.KeptRelease, other + "@2026.815.40": engine.KeptRelease,
			},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := start(t)
			for _, v := range c.versions {
				f.publish(v.site, v.version, v.daysAgo, nil)
			}
			plan := f.plan(pins.None())
			if got := deadOf(plan); !same(got, c.dead) {
				t.Errorf("dead: %v, want %v", got, c.dead)
			}
			for _, d := range plan.Dead {
				if d.Rule != engine.DeadUnaccessed(0) || d.Rule != "superseded and unaccessed for longer than P0D" {
					t.Errorf("the rule of dead %s: %q", d.Identity.Identity, d.Rule)
				}
			}
			if len(plan.Kept) != len(c.kept) {
				t.Errorf("kept: %v, want %v", named(plan.Kept), c.kept)
			}
			for identity, rule := range c.kept {
				if got := ruleFor(t, plan.Kept, identity); got != rule {
					t.Errorf("the rule of %s: %q, want %q", identity, got, rule)
				}
			}
		})
	}
}

// DocsGcAdapterTest.aCalverRowIsAReleaseAndAShaRowIsNot, with the other
// facts of a candidate.
func TestCandidates(t *testing.T) {
	f := start(t)
	f.publish(site, "2026.801.30", 10, nil)
	f.publish(site, shaA, 10, nil)
	// A read moves the last access, never the stamp.
	read := time.Now().Add(-time.Hour)
	f.exec(`UPDATE docs_site SET accessed_at = $1 WHERE version = $2`, read, shaA)

	candidates := f.enumerate()
	if len(candidates) != 2 {
		t.Fatalf("candidates: %+v", candidates)
	}
	by := map[string]engine.Candidate{}
	for _, c := range candidates {
		by[c.Identity] = c
	}
	release, working := by[site+"@2026.801.30"], by[site+"@"+shaA]
	if !release.Released {
		t.Error("a calver version is a release")
	}
	if working.Identity == "" || working.Released {
		t.Errorf("a sha version is not a release: %+v", working)
	}
	if release.Repository != repo || release.Group != repo+"/"+site {
		t.Errorf("the group is the site: %+v", release)
	}
	published := time.Now().Add(-10 * 24 * time.Hour)
	near := func(a, b time.Time) bool { return a.Sub(b).Abs() < time.Minute }
	if !near(release.LastAccessAt, published) || !near(release.StampedAt, published) {
		t.Errorf("an unread version: last access %v, stamp %v, want %v", release.LastAccessAt, release.StampedAt, published)
	}
	if !near(working.LastAccessAt, read) || !near(working.StampedAt, published) {
		t.Errorf("a read version: last access %v (want %v), stamp %v (want %v)", working.LastAccessAt, read, working.StampedAt, published)
	}
	// One blob per file: the volume path, the digest, the size, the arrival.
	if len(release.Blobs) != 3 {
		t.Fatalf("blobs: %+v", release.Blobs)
	}
	var keys []string
	for _, b := range release.Blobs {
		keys = append(keys, b.Key)
		info, err := os.Stat(filepath.Join(f.env.Data, filepath.FromSlash(strings.TrimPrefix(b.Key, "file:"))))
		if err != nil || info.Size() != b.Size || len(b.ID) != 64 || !near(b.StoredAt, published) {
			t.Errorf("blob %+v: file %v %v", b, info, err)
		}
	}
	dir := "file:docs/docs/@userflows/qits-githost/-/2026.801.30/"
	if want := []string{dir + "assets/app.css", dir + "font.woff", dir + "index.html"}; !same(keys, want) {
		t.Errorf("blob keys: %v, want %v", keys, want)
	}
	// The same bytes in two versions are two files with one id.
	fonts := map[string]int{}
	for _, c := range candidates {
		for _, b := range c.Blobs {
			if strings.HasSuffix(b.Key, "/font.woff") {
				fonts[b.ID]++
			}
		}
	}
	if len(fonts) != 1 {
		t.Errorf("the font's ids: %v", fonts)
	}
}

// DocsGcAdapterTest.versionAgeIsNumericForCalverAndAccessTimeForShasNeverLexical:
// 2026.101.x is below 2026.9.x as text and above it as numbers; two shas
// order by when they were last wanted, not by their hex.
func TestLess(t *testing.T) {
	f := start(t)
	f.publish(site, "2026.9.10", 40, nil)
	f.publish(site, "2026.101.10", 30, nil)
	f.publish(site, shaZ, 20, nil)
	f.publish(site, shaA, 10, nil)

	candidates := f.enumerate()
	sort.SliceStable(candidates, func(i, j int) bool { return f.a.Less(candidates[i], candidates[j]) })
	var got []string
	for _, c := range candidates {
		got = append(got, c.Identity)
	}
	want := []string{site + "@" + shaZ, site + "@" + shaA, site + "@2026.9.10", site + "@2026.101.10"}
	if !same(got, want) {
		t.Errorf("oldest first: %v, want %v", got, want)
	}

	// The order without a store: ties, and numbers too long for an integer.
	at := time.Now()
	c := func(identity string, last time.Time) engine.Candidate {
		return engine.Candidate{Repository: repo, Identity: identity, LastAccessAt: last}
	}
	for _, o := range []struct {
		name        string
		left, right engine.Candidate
	}{
		{"a sha is older than any calver", c("s@"+shaA, at), c("s@2026.1.1", at.Add(-time.Hour))},
		{"the last part is a number", c("s@2026.801.9", at), c("s@2026.801.10", at)},
		{"a leading zero changes nothing, the identity decides", c("s@2026.0801.1", at), c("s@2026.801.1", at)},
		{"a part longer than an integer", c("s@2026.1.99999999999999999999", at), c("s@2026.1.100000000000000000000", at)},
		{"two shas read at the same time: by identity", c("s@"+shaA, at), c("s@"+shaB, at)},
		{"two shas: by last read, not by text", c("s@"+shaZ, at.Add(-time.Hour)), c("s@"+shaA, at)},
		{"the version is after the last @", c("@a/b@2026.1.1", at), c("@a/b@2026.1.2", at)},
	} {
		if !f.a.Less(o.left, o.right) || f.a.Less(o.right, o.left) {
			t.Errorf("%s: %s is not older than %s", o.name, o.left.Identity, o.right.Identity)
		}
	}
	if x := c("s@2026.1.1", at); f.a.Less(x, x) {
		t.Error("a candidate is older than itself")
	}
}

// DocsGcAdapterTest.changelogSitesAreNeverOfferedAsCandidates: a changelog
// site is not listed, so nothing can delete it; the site beside it is.
func TestChangelogSitesAreNeverCandidates(t *testing.T) {
	f := start(t)
	changelog, apidocs := docsgc.ChangelogScope+"x", "@apidocs/x"
	for i := 0; i < 5; i++ {
		version := "2026.101." + string(rune('0'+1)) + string(rune('0'+i))
		f.publish(changelog, version, 10, nil)
		f.publish(apidocs, version, 10, nil)
	}
	candidates := f.enumerate()
	if len(candidates) != 5 {
		t.Errorf("candidates: %d, want the 5 of %s", len(candidates), apidocs)
	}
	for _, c := range candidates {
		if !strings.HasPrefix(c.Identity, apidocs+"@") {
			t.Errorf("a candidate that is not of %s: %s", apidocs, c.Identity)
		}
	}
	// A whole run deletes three versions of the other site and no changelog.
	plan := f.plan(pins.None())
	applied := f.delete(plan, nothingYoung())
	if len(applied.Deleted) != 3 || len(applied.Errors) != 0 {
		t.Errorf("applied: %+v", applied)
	}
	if n := f.count(`SELECT count(*) FROM docs_site WHERE name = $1`, changelog); n != 5 {
		t.Errorf("changelog versions left: %d, want 5", n)
	}
	for _, k := range plan.Kept {
		if strings.HasPrefix(k.Identity, changelog) {
			t.Errorf("a changelog version is in the plan: %+v", k)
		}
	}
	f.wantWhole(changelog, "2026.101.10")
}

// DocsGcAdapterTest.aCollectedShaVersionTakesItsMetadataWithIt: the version's
// metadata (here a column of its row) and its files go with it.
func TestADeletedVersionTakesItsMetadataAndFiles(t *testing.T) {
	f := start(t)
	f.publish(site, shaA, 200, map[string]string{"git.branch.name": "feature/x", "git.commit.hash": shaA})
	f.publish(site, "2026.801.30", 10, nil)
	if n := f.count(`SELECT count(*) FROM docs_site WHERE meta ? 'git.branch.name'`); n != 1 {
		t.Fatalf("versions with metadata: %d", n)
	}

	plan := f.plan(pins.None())
	applied := f.delete(plan, nothingYoung())

	if got := named(applied.Deleted); !same(got, []string{site + "@" + shaA}) {
		t.Errorf("deleted: %v", got)
	}
	if len(applied.Errors) != 0 || len(applied.Withheld) != 0 || applied.AlreadyGone != 0 {
		t.Errorf("applied: %+v", applied)
	}
	if n := f.count(`SELECT count(*) FROM docs_site WHERE meta ? 'git.branch.name'`); n != 0 {
		t.Errorf("metadata left: %d", n)
	}
	f.wantGone(site, shaA)
	f.wantWhole(site, "2026.801.30")
	if len(applied.Freed) != 3 || engine.Bytes(applied.Freed) == 0 {
		t.Errorf("freed: %+v", applied.Freed)
	}
}

// DocsGcAdapterTest.aDeadVersionIsDeletedByTheFirstRunThatFindsIt
// (qits-1732): a version nothing keeps, past the real grace window, goes on
// the run that finds it dead, files and all.
func TestADeadVersionGoesOnTheFirstRun(t *testing.T) {
	f := start(t)
	f.publish(site, shaA, 200, nil)
	f.publish(site, "2026.801.30", 10, nil)

	now := time.Now()
	applied := f.delete(f.plan(pins.None()), engine.GraceAt(now, settings.DefaultGrace))

	if got := named(applied.Deleted); !same(got, []string{site + "@" + shaA}) || len(applied.Withheld) != 0 || len(applied.Errors) != 0 {
		t.Errorf("applied: %+v", applied)
	}
	f.wantGone(site, shaA)
	f.wantWhole(site, "2026.801.30")
	// A run with nothing dead still works.
	if again := f.delete(f.plan(pins.None()), engine.GraceAt(now, settings.DefaultGrace)); len(again.Deleted)+len(again.Errors)+len(again.Withheld) != 0 {
		t.Errorf("the second run: %+v", again)
	}
}

// The grace window withholds a version whole: when the version is young,
// and when one of its files is.
func TestGraceWithholdsAVersionWhole(t *testing.T) {
	f := start(t)
	f.publish(site, "2026.801.30", 10, nil)
	f.publish(site, "2026.701.20", 20, nil)
	f.publish(site, "2026.601.10", 30, nil) // old: goes
	f.publish(site, shaA, 30, nil)          // an old version with one young file
	f.publish(site, shaB, 30, nil)          // an old publish time, but it arrived here just now (a copy)
	shaC := strings.Repeat("c", 40)
	f.publish(site, shaC, 0, nil) // published now
	f.exec(`UPDATE stored_file SET stored_at = now() WHERE path = $1`, "docs/docs/"+site+"/-/"+shaA+"/font.woff")
	f.exec(`UPDATE docs_site SET stored_at = now() WHERE version = $1`, shaB)

	plan := f.plan(pins.None())
	if len(plan.Dead) != 4 {
		t.Fatalf("dead: %v", deadOf(plan))
	}
	applied := f.delete(plan, engine.GraceAt(time.Now(), settings.DefaultGrace))

	if got := named(applied.Deleted); !same(got, []string{site + "@2026.601.10"}) {
		t.Errorf("deleted: %v", got)
	}
	want := []string{site + "@" + shaA, site + "@" + shaB, site + "@" + shaC}
	if got := named(applied.Withheld); !same(got, want) {
		t.Errorf("withheld: %v, want %v", got, want)
	}
	if len(applied.Errors) != 0 || len(applied.Freed) != 3 {
		t.Errorf("applied: %+v", applied)
	}
	f.wantGone(site, "2026.601.10")
	for _, v := range []string{shaA, shaB, shaC, "2026.701.20", "2026.801.30"} {
		f.wantWhole(site, v)
	}
}

// A version that is gone between the plan and the delete is one error line;
// the rest of the plan is still done. A version published again in between
// is young and withheld.
func TestTheStoreMovedSinceThePlan(t *testing.T) {
	f := start(t)
	f.publish(site, "2026.801.30", 10, nil)
	f.publish(site, "2026.701.20", 20, nil)
	f.publish(site, "2026.601.10", 30, nil)
	f.publish(site, shaA, 30, nil)
	f.publish(site, shaB, 30, nil)

	plan := f.plan(pins.None())
	if _, err := docs.Delete(context.Background(), f.env.Deps, repo, site, "2026.601.10"); err != nil {
		t.Fatal(err)
	}
	if _, err := docs.Delete(context.Background(), f.env.Deps, repo, site, shaB); err != nil {
		t.Fatal(err)
	}
	f.publish(site, shaB, 0, nil)
	// An identity no adapter could have made: one line, nothing else.
	plan.Dead = append(plan.Dead, engine.Dead{Identity: engine.Identity{Repository: repo, Identity: "no-version"}})

	applied := f.delete(plan, engine.GraceAt(time.Now(), settings.DefaultGrace))

	if got := named(applied.Deleted); !same(got, []string{site + "@" + shaA}) {
		t.Errorf("deleted: %v", got)
	}
	if got := named(applied.Withheld); !same(got, []string{site + "@" + shaB}) {
		t.Errorf("withheld: %v", got)
	}
	wantErrors := []string{
		site + "@2026.601.10: no such docs row — the store moved since planning",
		"no-version: not a docs identity (<site>@<version>)",
	}
	if !same(applied.Errors, wantErrors) || applied.AlreadyGone != 1 {
		t.Errorf("errors: %q (already gone %d), want %q", applied.Errors, applied.AlreadyGone, wantErrors)
	}
	f.wantGone(site, shaA)
	f.wantWhole(site, shaB)
	f.wantWhole(site, "2026.801.30")
}

// End to end: publish through the real route, plan with pins, delete, then
// look at the rows and the volume. A digest pin keeps the version that
// holds the pinned bytes; nothing else names a docs version.
func TestEndToEnd(t *testing.T) {
	f := start(t)
	other := "@qits/ui-components"
	f.publish(site, "2026.601.10", 400, nil)
	f.publish(site, "2026.701.20", 300, nil)
	f.publish(site, "2026.801.30", 200, nil)
	f.publish(site, shaA, 100, nil)
	f.publish(site, shaB, 100, nil)
	f.publish(other, "2026.601.10", 400, nil)
	f.publish(other, "1.2.3", 400, nil) // not calver: a working artifact
	f.publish(docsgc.ChangelogScope+"qits-githost", "2026.601.10", 400, nil)

	// The pin names the bytes of one file of the sha version.
	var pinned string
	for _, c := range f.enumerate() {
		if c.Identity == site+"@"+shaB {
			for _, b := range c.Blobs {
				if strings.HasSuffix(b.Key, "/index.html") {
					pinned = b.ID
				}
			}
		}
	}
	if !pins.Digest.MatchString(pinned) {
		t.Fatalf("no blob to pin: %q", pinned)
	}
	p := pins.None()
	p.Blobs.Add(pinned)
	// Pins of the other kinds name no docs version, whatever they hold.
	p.NpmDependencies.Add(other + "@1.2.3")
	p.Deployments[site] = pins.Set{"2026.601.10": {}}

	plan := f.plan(p)
	wantDead := []string{other + "@1.2.3", site + "@2026.601.10", site + "@" + shaA}
	if got := deadOf(plan); !same(got, wantDead) {
		t.Fatalf("dead: %v, want %v", got, wantDead)
	}
	for identity, rule := range map[string]string{
		site + "@" + shaB:      pins.ByCI,
		site + "@2026.701.20":  engine.KeptRelease,
		site + "@2026.801.30":  engine.KeptRelease,
		other + "@2026.601.10": engine.KeptRelease,
	} {
		if got := ruleFor(t, plan.Kept, identity); got != rule {
			t.Errorf("the rule of %s: %q, want %q", identity, got, rule)
		}
	}
	// The font is the same bytes in every version, but each version has its
	// own file: a dead version's font is not retained by a kept version.
	figures := plan.Figures("", nil)
	if figures.Released != 9 || len(figures.Sweepable) != 9 {
		t.Errorf("figures: released %d, sweepable %d, want 9 and 9", figures.Released, len(figures.Sweepable))
	}

	applied := f.delete(plan, engine.GraceAt(time.Now(), settings.DefaultGrace))
	if got := named(applied.Deleted); !same(got, wantDead) || len(applied.Errors) != 0 || len(applied.Withheld) != 0 {
		t.Errorf("applied: %+v", applied)
	}
	if len(applied.Freed) != 9 {
		t.Errorf("freed: %d files, want 9", len(applied.Freed))
	}
	for _, b := range applied.Freed {
		if _, err := os.Stat(filepath.Join(f.env.Data, filepath.FromSlash(strings.TrimPrefix(b.Key, "file:")))); !os.IsNotExist(err) {
			t.Errorf("a freed file is still on the volume: %s (%v)", b.Key, err)
		}
	}
	f.wantGone(other, "1.2.3")
	f.wantGone(site, "2026.601.10")
	f.wantGone(site, shaA)
	f.wantWhole(site, shaB)
	f.wantWhole(site, "2026.701.20")
	f.wantWhole(site, "2026.801.30")
	f.wantWhole(other, "2026.601.10")
	f.wantWhole(docsgc.ChangelogScope+"qits-githost", "2026.601.10")
	// A kept version is still served; a deleted one is not.
	agent := f.env.Idp.Agent(t)
	if res, _ := f.env.Request(t, "GET", docs.Mount+"/"+repo+"/"+site+"/-/2026.801.30/index.html", agent, ""); res.StatusCode != 200 {
		t.Errorf("a kept version's file: %d", res.StatusCode)
	}
	if res, _ := f.env.Request(t, "GET", docs.Mount+"/"+repo+"/"+site+"/-/2026.601.10/index.html", agent, ""); res.StatusCode != 404 {
		t.Errorf("a deleted version's file: %d", res.StatusCode)
	}
	// The second run finds nothing to do.
	if again := f.plan(p); len(again.Dead) != 0 {
		t.Errorf("the second plan: %v", deadOf(again))
	}
}
