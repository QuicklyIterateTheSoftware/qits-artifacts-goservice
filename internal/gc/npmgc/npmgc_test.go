package npmgc

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/contenthash"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/pins"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/settings"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/npm"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/sbom"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

// The engine over npm's facts, case by case, against real rows and files: a
// port of NpmPackagesGcAdapterTest. Every version is published through the
// real route with a CI run's token. What HTTP cannot do (an old publish
// time, a version no dist-tag names) is set with SQL or the family API here,
// in the test only.

func TestMain(m *testing.M) { testkit.Main(m) }

const (
	ui      = "@qits/ui-components"
	appName = "@qits/app"
	// fixtureTag is the dist-tag every fixture publish goes under. A publish
	// always moves a tag; the fixture removes this one again, so a version
	// has no tag unless the case gives it one.
	fixtureTag = "fixture"
)

type fixture struct {
	t   *testing.T
	env *testkit.Env
	ctx context.Context
	ci  string
	a   *Adapter
}

func start(t *testing.T) *fixture {
	t.Helper()
	env := testkit.Start(t, testkit.Options{
		Families: []app.Family{repositories.Family(), npm.Family(), sbom.Family(), contenthash.Family()},
	})
	return &fixture{t: t, env: env, ctx: t.Context(), ci: env.Idp.CIRun(t), a: New(env.Deps, settings.Defaults(testkit.Domain))}
}

func daysAgo(days int) time.Time { return time.Now().Add(-time.Duration(days) * 24 * time.Hour) }

// published is how a fixture version differs from the plain one.
type published struct {
	// accessed is the last read of the tarball; zero: never read.
	accessed time.Time
	// manifest is added to the version's manifest, as raw JSON members.
	manifest string
	// contentHash is sent with the publish when set.
	contentHash string
	// storedAt is when the tarball's bytes arrived; zero: 30 days ago, so a
	// case is about the rule and not about the grace window.
	storedAt time.Time
}

func dependencies(name, spec string) published {
	return published{manifest: `"dependencies":{"` + name + `":"` + spec + `"}`}
}

func (f *fixture) do(method, path, body string, headers ...string) (*http.Response, string) {
	f.t.Helper()
	req, err := http.NewRequest(method, f.env.URL+path, strings.NewReader(body))
	if err != nil {
		f.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+f.ci)
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	return f.env.Do(f.t, req)
}

func escaped(name string) string { return strings.Replace(name, "/", "%2f", 1) }

// version publishes name@version through PUT /artifacts/npm/npm/<package>
// and then sets its times. It returns the version as the store has it.
func (f *fixture) version(name, version string, createdAt time.Time, how ...published) npm.Version {
	f.t.Helper()
	var p published
	if len(how) > 0 {
		p = how[0]
	}
	tarball := []byte("the tarball of " + name + "@" + version)
	manifest := `{"name":"` + name + `","version":"` + version + `"`
	if p.manifest != "" {
		manifest += "," + p.manifest
	}
	manifest += "}"
	document := `{"_id":"` + name + `","name":"` + name + `","dist-tags":{"` + fixtureTag + `":"` + version + `"},` +
		`"versions":{"` + version + `":` + manifest + `},"_attachments":{"` + name + "-" + version + `.tgz":{` +
		`"content_type":"application/octet-stream","data":"` + base64.StdEncoding.EncodeToString(tarball) + `","length":` + strconv.Itoa(len(tarball)) + `}}}`
	var headers []string
	if p.contentHash != "" {
		headers = []string{npm.ContentHashHeader, p.contentHash}
	}
	if res, body := f.do("PUT", npm.Mount+"/npm/"+escaped(name), document, headers...); res.StatusCode != 201 {
		f.t.Fatalf("publish %s@%s: %d %s", name, version, res.StatusCode, body)
	}
	if _, err := npm.DeleteDistTag(f.ctx, f.env.Deps, "npm", name, fixtureTag); err != nil {
		f.t.Fatal(err)
	}
	storedAt := p.storedAt
	if storedAt.IsZero() {
		storedAt = daysAgo(30)
	}
	var accessed *time.Time
	if !p.accessed.IsZero() {
		accessed = &p.accessed
	}
	f.exec(`UPDATE npm_version SET created_at = $4 WHERE repository = $1 AND package_name = $2 AND version = $3`, "npm", name, version, createdAt)
	f.exec(`UPDATE stored_file SET stored_at = $4, accessed_at = $5 WHERE path =
		(SELECT tarball_path FROM npm_version WHERE repository = $1 AND package_name = $2 AND version = $3)`, "npm", name, version, storedAt, accessed)
	v, ok := f.find(name, version)
	if !ok {
		f.t.Fatalf("%s@%s is not in the store after its publish", name, version)
	}
	return v
}

func (f *fixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.env.Pool.Exec(f.ctx, sql, args...); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) find(name, version string) (npm.Version, bool) {
	f.t.Helper()
	v, ok, err := f.a.find(f.ctx, "npm", name, version)
	if err != nil {
		f.t.Fatal(err)
	}
	return v, ok
}

// distTag points a tag at a published version through the real route.
func (f *fixture) distTag(name, tag, version string) {
	f.t.Helper()
	if res, body := f.do("PUT", npm.Mount+"/npm/-/package/"+escaped(name)+"/dist-tags/"+tag, `"`+version+`"`); res.StatusCode != 200 {
		f.t.Fatalf("dist-tag %s of %s: %d %s", tag, name, res.StatusCode, body)
	}
}

// sbom publishes the SBOM of an npm version through the real route.
func (f *fixture) sbom(name, version, document string) {
	f.t.Helper()
	if res, body := f.do("PUT", sbom.Mount+"/npm/"+name+"/-/"+version, document); res.StatusCode != 201 {
		f.t.Fatalf("sbom of %s@%s: %d %s", name, version, res.StatusCode, body)
	}
}

func referencing(coordinates ...string) *pins.Pins {
	p := pins.None()
	for _, c := range coordinates {
		p.NpmDependencies.Add(c)
	}
	return p
}

// plan is what a run does with the type: enumerate once, ask the keeps,
// apply the one rule. The window is zero, as shipped.
func (f *fixture) plan(p *pins.Pins) engine.Plan {
	f.t.Helper()
	candidates, err := f.a.Enumerate(f.ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	pinned, err := f.a.PinnedBy(f.ctx, candidates, p)
	if err != nil {
		f.t.Fatal(err)
	}
	return engine.OwnPlan(f.a.Less, candidates, 0, time.Now(), engine.Keeps(pinned, p), nil)
}

func (f *fixture) delete(plan engine.Plan, grace engine.Grace) engine.Applied {
	f.t.Helper()
	applied, err := f.a.Delete(f.ctx, plan, grace)
	if err != nil {
		f.t.Fatal(err)
	}
	return applied
}

// sixHours is the shipped grace window of a run that starts now.
func sixHours() engine.Grace { return engine.GraceAt(time.Now(), settings.DefaultGrace) }

func dead(plan engine.Plan) []string {
	out := []string{}
	for _, d := range plan.Dead {
		out = append(out, d.Identity.Identity)
	}
	sort.Strings(out)
	return out
}

func identities(list []engine.Identity) []string {
	out := []string{}
	for _, i := range list {
		out = append(out, i.Identity)
	}
	sort.Strings(out)
	return out
}

func ruleFor(t *testing.T, plan engine.Plan, identity string) string {
	t.Helper()
	for _, k := range plan.Kept {
		if k.Identity == identity {
			return k.Rule
		}
	}
	t.Errorf("%s is not kept: dead %v", identity, dead(plan))
	return ""
}

// onDisk reports whether the version's tarball file is on the volume.
func (f *fixture) onDisk(v npm.Version) bool {
	f.t.Helper()
	_, err := os.Stat(filepath.Join(f.env.Data, filepath.FromSlash(v.TarballPath)))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		f.t.Fatal(err)
	}
	return err == nil
}

// hasFileRow reports whether the tarball has its stored_file row.
func (f *fixture) hasFileRow(v npm.Version) bool {
	f.t.Helper()
	_, err := f.env.Deps.Files.Get(f.ctx, v.TarballPath)
	if err != nil && !errors.Is(err, files.ErrNotFound) {
		f.t.Fatal(err)
	}
	return err == nil
}

// tombstone returns the tombstone's tarball hash, and whether there is one.
func (f *fixture) tombstone(name, version string) (string, bool) {
	f.t.Helper()
	rows, err := f.env.Pool.Query(f.ctx, `SELECT coalesce(tarball_sha256, '') FROM npm_version_tombstone
		WHERE repository = 'npm' AND package_name = $1 AND version = $2`, name, version)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	if !rows.Next() {
		return "", false
	}
	var sha string
	if err := rows.Scan(&sha); err != nil {
		f.t.Fatal(err)
	}
	return strings.TrimSpace(sha), true
}

// gone asserts that a version left whole: no row, no file row, no file, and
// a tombstone with the tarball's hash.
func (f *fixture) gone(v npm.Version) {
	f.t.Helper()
	name := v.Package + "@" + v.Version
	if _, ok := f.find(v.Package, v.Version); ok {
		f.t.Errorf("%s: the version row is still there", name)
	}
	if f.hasFileRow(v) {
		f.t.Errorf("%s: the stored_file row is still there", name)
	}
	if f.onDisk(v) {
		f.t.Errorf("%s: the tarball is still on the volume", name)
	}
	if sha, ok := f.tombstone(v.Package, v.Version); !ok || sha != v.SHA256 {
		f.t.Errorf("%s: tombstone %q %v, want the tarball's hash %s", name, sha, ok, v.SHA256)
	}
}

// whole asserts that a version is untouched: row, file row, file, no tombstone.
func (f *fixture) whole(v npm.Version) {
	f.t.Helper()
	name := v.Package + "@" + v.Version
	if _, ok := f.find(v.Package, v.Version); !ok {
		f.t.Errorf("%s: the version row is gone", name)
	}
	if !f.hasFileRow(v) {
		f.t.Errorf("%s: the stored_file row is gone", name)
	}
	if !f.onDisk(v) {
		f.t.Errorf("%s: the tarball is not on the volume", name)
	}
	if _, ok := f.tombstone(v.Package, v.Version); ok {
		f.t.Errorf("%s: there is a tombstone", name)
	}
}

func blobKeys(versions ...npm.Version) map[string]struct{} {
	out := map[string]struct{}{}
	for _, v := range versions {
		out["file:"+v.TarballPath] = struct{}{}
	}
	return out
}

func TestStrategyAndNote(t *testing.T) {
	if Strategy != "NpmPackagesGcStrategy" {
		t.Error(Strategy)
	}
	if !strings.HasPrefix(Note, "npm-packages collects a published version only when nothing kept still needs it (qits-740). Kept, in order: a version a manifest on some repository's main pins — lockfiles reached through") ||
		!strings.HasSuffix(Note, "also one that nothing keeps and that is collected. See NpmPackagesGcAdapter for why releases were kept forever from 2026-09-05 until then.") {
		t.Error(Note)
	}
	var _ engine.Prober = New(nil, settings.Settings{})
	same(t, "fail closed", failClosed("a@1", "why"), "npm collects nothing this run: a@1: why. A partial closure is never a deletion, so every npm identity is kept")
	same(t, "dist-tag", keptByDistTag("main"), "the main dist-tag names this version")
}

// anOldReleaseNothingNamesIsCondemnedWhileTheNewestTwoAreKept
func TestAnOldReleaseNothingNamesDiesAndTheNewestTwoAreKept(t *testing.T) {
	f := start(t)
	oldest := f.version(ui, "0.0.1", daysAgo(400))
	older := f.version(ui, "0.0.4", daysAgo(380))
	f.version(ui, "2026.801.63140", daysAgo(360))
	f.version(ui, "2026.801.85149", daysAgo(340))

	plan := f.plan(pins.None())

	same(t, "dead", dead(plan), []string{ui + "@0.0.1", ui + "@0.0.4"})
	released := map[string]struct{}{}
	for _, d := range plan.Dead {
		for _, b := range d.Blobs {
			released[b.Key] = struct{}{}
		}
	}
	same(t, "released blobs", released, blobKeys(oldest, older))
	same(t, "rule", ruleFor(t, plan, ui+"@2026.801.63140"), engine.KeptRelease)
	same(t, "rule", ruleFor(t, plan, ui+"@2026.801.85149"), engine.KeptRelease)

	// The candidate, field by field.
	candidates, err := f.a.Enumerate(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	c := candidates[0]
	if c.Repository != "npm" || c.Identity != ui+"@0.0.1" || c.Group != "npm/"+ui || !c.Released ||
		!c.StampedAt.Equal(oldest.PublishedAt) || !c.LastAccessAt.Equal(oldest.PublishedAt) || len(c.Blobs) != 1 ||
		c.Blobs[0] != engine.FileBlob(oldest.TarballPath, oldest.SHA256, oldest.SizeBytes, oldest.StoredAt) {
		t.Errorf("candidate: %+v", c)
	}
}

// aReleaseReachedOnlyThroughAKeptVersionsDependenciesIsKeptNamingTheReferrer
func TestAReleaseReachedThroughAKeptVersionsDependenciesIsKept(t *testing.T) {
	// app's newest release depends on ui ^1.0.0. ui 1.0.0 is below ui's own
	// newest two and nothing pins it: only the edge keeps it, and the line
	// names the referrer. ui 2.0.0 satisfies nothing kept and goes.
	f := start(t)
	f.version(appName, "1.0.0", daysAgo(400))
	f.version(appName, "1.1.0", daysAgo(400), dependencies(ui, "^1.0.0"))
	f.version(ui, "1.0.0", daysAgo(400))
	f.version(ui, "2.0.0", daysAgo(400))
	f.version(ui, "3.0.0", daysAgo(400))
	f.version(ui, "4.0.0", daysAgo(400))

	plan := f.plan(pins.None())

	same(t, "rule", ruleFor(t, plan, ui+"@1.0.0"), "a dependency of "+appName+"@1.1.0, which is kept")
	same(t, "dead", dead(plan), []string{ui + "@2.0.0"})
}

// aReleaseAKeptVersionsSbomNamesIsKept
func TestAReleaseAKeptVersionsSBOMNamesIsKept(t *testing.T) {
	// The range would take the newest; the build locked an older one, and
	// the document says which.
	f := start(t)
	f.version(appName, "1.0.0", daysAgo(400))
	f.version(ui, "1.0.0", daysAgo(400))
	f.version(ui, "2.0.0", daysAgo(400))
	f.version(ui, "3.0.0", daysAgo(400))
	f.version(ui, "4.0.0", daysAgo(400))
	f.sbom(appName, "1.0.0", `{"bomFormat":"CycloneDX","specVersion":"1.5","components":[{"purl":"pkg:npm/%40qits/ui-components@2.0.0"}]}`)
	// An SBOM of another package type with the same name and version is not read.
	if res, body := f.do("PUT", sbom.Mount+"/maven/"+appName+"/-/1.0.0",
		`{"bomFormat":"CycloneDX","specVersion":"1.5","components":[{"purl":"pkg:npm/%40qits/ui-components@1.0.0"}]}`); res.StatusCode != 201 {
		t.Fatalf("maven sbom: %d %s", res.StatusCode, body)
	}
	entry, ok, err := sbom.Find(f.ctx, f.env.Pool, "npm", appName, "1.0.0")
	if err != nil || !ok {
		t.Fatalf("the sbom is not stored: %v", err)
	}

	plan := f.plan(pins.None())

	same(t, "rule", ruleFor(t, plan, ui+"@2.0.0"), "named by the SBOM of "+appName+"@1.0.0, which is kept")
	same(t, "dead", dead(plan), []string{ui + "@1.0.0"})
	// Reading the SBOM for the closure is not a use of it.
	if after, _, _ := sbom.Find(f.ctx, f.env.Pool, "npm", appName, "1.0.0"); !reflectEqualTimes(after.AccessedAt, entry.AccessedAt) {
		t.Errorf("the closure moved the SBOM's accessed_at: %v -> %v", entry.AccessedAt, after.AccessedAt)
	}
}

func reflectEqualTimes(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

// aClosureThatCannotBeCompletedCollectsNothingNpmThatRun
func TestAClosureThatCannotBeFinishedDeletesNothing(t *testing.T) {
	// A kept version depends on a stored package through a spec the rule
	// cannot read. So nothing says which version it installs, and nothing
	// says what is safe to delete. Every identity stays, a prerelease and
	// another package too, and every line names the version and the
	// reason. A manifest pin still reports itself first, and the adapter
	// warns (qits-3560).
	const other = "@qits/other"
	f := start(t)
	f.version(appName, "1.0.0", daysAgo(400), dependencies(ui, "file:../ui"))
	f.version(ui, "1.0.0", daysAgo(400))
	f.version(ui, "2.0.0", daysAgo(400))
	f.version(ui, "3.0.0", daysAgo(400))
	f.version(ui, "4.0.0-main.gab854a1", daysAgo(400))
	f.version(other, "1.0.0", daysAgo(400))
	f.version(other, "2.0.0", daysAgo(400))
	f.version(other, "3.0.0", daysAgo(400))

	plan := f.plan(referencing(ui + "@2.0.0"))

	same(t, "dead", dead(plan), []string{})
	want := "npm collects nothing this run: " + appName + "@1.0.0: its dependencies entry " + ui +
		"@file:../ui is not a range or dist-tag this rule can resolve. A partial closure is never a deletion, so every npm identity is kept"
	same(t, "rule", ruleFor(t, plan, ui+"@1.0.0"), want)
	same(t, "rule", ruleFor(t, plan, ui+"@4.0.0-main.gab854a1"), want)
	same(t, "rule", ruleFor(t, plan, ui+"@3.0.0"), want) // also what the newest-2 rule would have kept
	same(t, "rule", ruleFor(t, plan, other+"@1.0.0"), want)
	same(t, "rule", ruleFor(t, plan, ui+"@2.0.0"), pins.ByManifest)
	warnings := f.a.Warnings()
	if len(warnings) != 1 {
		t.Fatalf("warnings %+v", warnings)
	}
	same(t, "warning", warnings[0].Identity, appName+"@1.0.0")
	same(t, "type", warnings[0].Type, "npm-packages")
	same(t, "repository", warnings[0].Repository, "npm")
	same(t, "problem", warnings[0].Problem, "its dependencies entry "+ui+"@file:../ui is not a range or dist-tag this rule can resolve")
	same(t, "action", warnings[0].Action, engine.KeptWholeType("npm-packages"))
}

// qits-3560: a kept version whose manifest is damaged may need an old
// version of another package, so nothing npm dies.
func TestADamagedKeptManifestDeletesNothing(t *testing.T) {
	const other = "@qits/other"
	f := start(t)
	f.version(ui, "1.0.0", daysAgo(400))
	f.version(ui, "2.0.0", daysAgo(400))
	f.version(ui, "3.0.0", daysAgo(400))
	f.version(other, "1.0.0", daysAgo(400))
	f.version(other, "2.0.0", daysAgo(400))
	f.version(other, "3.0.0", daysAgo(400))
	f.exec("update npm_version set manifest_json = '' where package_name = $1 and version = $2", ui, "3.0.0")
	plan := f.plan(pins.None())
	same(t, "dead", dead(plan), []string{})
	if rule := ruleFor(t, plan, other+"@1.0.0"); !strings.HasPrefix(rule, "npm collects nothing this run: "+ui+"@3.0.0: ") {
		t.Errorf("rule %q", rule)
	}
	if w := f.a.Warnings(); len(w) != 1 || w[0].Identity != ui+"@3.0.0" {
		t.Errorf("warnings %+v", w)
	}
}

// qits-3560: a version no rule keeps is never walked. A damaged manifest
// there is collected as dead, and the probe names it.
func TestAnUnkeptDamagedManifestIsCollectedWithAWarning(t *testing.T) {
	f := start(t)
	f.version(ui, "1.0.0", daysAgo(400))
	f.version(ui, "2.0.0", daysAgo(400))
	f.version(ui, "3.0.0", daysAgo(400))
	f.exec("update npm_version set manifest_json = '' where package_name = $1 and version = $2", ui, "1.0.0")
	plan := f.plan(pins.None())
	same(t, "dead", dead(plan), []string{ui + "@1.0.0"})
	if w := f.a.Warnings(); len(w) != 0 {
		t.Errorf("warnings %+v", w)
	}
	probed := f.a.Probe(context.Background(), plan.Dead)
	if len(probed) != 1 || probed[0].Identity != ui+"@1.0.0" || probed[0].Action != engine.CollectedBroken {
		t.Errorf("probed %+v", probed)
	}
}

// noPrereleaseSurvivesAZeroWindowNotEvenTheOnePublishedAMomentAgo
func TestNoPrereleaseSurvivesAZeroWindow(t *testing.T) {
	// A prerelease is no release, so the newest-2 rule does not keep it.
	// With the window at zero all four builds are dead: the one installed
	// yesterday and the one published a moment ago too. What saves the
	// newest is the grace window: its row was written now, so a run
	// withholds it whole, and the plan's figures say so.
	f := start(t)
	release := f.version(ui, "2026.801.85149", daysAgo(200))
	coldest := f.version(ui, "2026.801.63140-main.gab854a1", daysAgo(400))
	cold := f.version(ui, "2026.801.85149-main.g21655ba", daysAgo(300))
	installed := f.version(ui, "2026.801.85149-main.g0fe7780", daysAgo(400), published{accessed: daysAgo(1)})
	newest := f.version(ui, "2026.801.85149-main.gd43d710", time.Now())

	plan := f.plan(pins.None())

	same(t, "dead", dead(plan), []string{
		ui + "@2026.801.63140-main.gab854a1", ui + "@2026.801.85149-main.g0fe7780",
		ui + "@2026.801.85149-main.g21655ba", ui + "@2026.801.85149-main.gd43d710",
	})
	same(t, "kept", identities(plan.Kept), []string{ui + "@2026.801.85149"})

	grace := sixHours()
	figures := plan.Figures("", &grace)
	keys := func(blobs []engine.Blob) map[string]struct{} {
		out := map[string]struct{}{}
		for _, b := range blobs {
			out[b.Key] = struct{}{}
		}
		return out
	}
	same(t, "sweepable", keys(figures.Sweepable), blobKeys(coldest, cold, installed))
	same(t, "withheld", keys(figures.Withheld), blobKeys(newest)) // its bytes are a month old; its row is not

	applied := f.delete(plan, grace)
	same(t, "deleted", identities(applied.Deleted), []string{
		ui + "@2026.801.63140-main.gab854a1", ui + "@2026.801.85149-main.g0fe7780", ui + "@2026.801.85149-main.g21655ba",
	})
	same(t, "withheld", identities(applied.Withheld), []string{ui + "@2026.801.85149-main.gd43d710"})
	same(t, "errors", applied.Errors, []string{})
	same(t, "freed", keys(applied.Freed), blobKeys(coldest, cold, installed))
	f.gone(coldest)
	f.gone(cold)
	f.gone(installed)
	f.whole(newest)
	f.whole(release)

	// The last read counts for the candidate, also when it does not keep it.
	candidates, _ := f.a.Enumerate(f.ctx)
	for _, c := range candidates {
		if c.LastAccessAt.IsZero() || c.LastAccessAt.Before(c.StampedAt) {
			t.Errorf("%s: last access %v before its stamp %v", c.Identity, c.LastAccessAt, c.StampedAt)
		}
	}
}

func TestTheLastReadIsTheCandidatesLastAccess(t *testing.T) {
	f := start(t)
	read := daysAgo(1)
	v := f.version(ui, "1.0.0-main.g0fe7780", daysAgo(400), published{accessed: read})
	candidates, err := f.a.Enumerate(f.ctx)
	if err != nil || len(candidates) != 1 {
		t.Fatalf("%v %v", candidates, err)
	}
	c := candidates[0]
	if c.Released || c.LastAccessAt.Sub(read).Abs() > time.Millisecond || !c.StampedAt.Equal(v.PublishedAt) {
		t.Errorf("candidate: %+v", c)
	}
	// With a window, the read keeps it.
	pinned, _ := f.a.PinnedBy(f.ctx, candidates, pins.None())
	plan := engine.OwnPlan(f.a.Less, candidates, 30*24*time.Hour, time.Now(), engine.Keeps(pinned, pins.None()), nil)
	same(t, "rule", ruleFor(t, plan, ui+"@1.0.0-main.g0fe7780"), "accessed inside the P30D window")
}

// aVersionSomeRepositorysLockfileStillResolvesIsKeptUnderThePinItIsNamedBy
func TestAVersionALockfileResolvesIsKeptByItsPin(t *testing.T) {
	f := start(t)
	f.version(ui, "0.0.1", daysAgo(400))
	f.version(ui, "0.0.4", daysAgo(400))
	f.version(ui, "2026.801.63140", daysAgo(360))
	f.version(ui, "2026.801.85149", daysAgo(350))

	referenced := f.plan(referencing(ui + "@0.0.4"))

	same(t, "dead", dead(referenced), []string{ui + "@0.0.1"}) // the pinned old release outlives the other one
	same(t, "rule", ruleFor(t, referenced, ui+"@0.0.4"), pins.ByManifest)

	// The pin reaches a prerelease too. A cold build that a lockfile still
	// resolves outlives the build beside it.
	f.version(ui, "2026.801.85149-main.gab854a1", daysAgo(400))
	f.version(ui, "2026.801.85149-main.g21655ba", daysAgo(400))

	pinnedBuild := f.plan(referencing(ui + "@2026.801.85149-main.gab854a1"))

	same(t, "rule", ruleFor(t, pinnedBuild, ui+"@2026.801.85149-main.gab854a1"), pins.ByManifest)
	same(t, "dead", dead(pinnedBuild), []string{ui + "@0.0.1", ui + "@0.0.4", ui + "@2026.801.85149-main.g21655ba"})
}

func TestThePinIsNamedBeforeTheClosureAndTheDistTag(t *testing.T) {
	f := start(t)
	f.version(appName, "1.0.0", daysAgo(400), dependencies(ui, "1.0.0-a"))
	f.version(ui, "1.0.0-a", daysAgo(400))
	f.version(ui, "1.0.0-b", daysAgo(400))
	f.distTag(ui, "main", "1.0.0-a")
	f.distTag(ui, "next", "1.0.0-b")

	// Closure before dist-tag.
	plan := f.plan(pins.None())
	same(t, "rule", ruleFor(t, plan, ui+"@1.0.0-a"), "a dependency of "+appName+"@1.0.0, which is kept")
	same(t, "rule", ruleFor(t, plan, ui+"@1.0.0-b"), "the next dist-tag names this version")
	// Pin before both.
	plan = f.plan(referencing(ui+"@1.0.0-a", ui+"@1.0.0-b"))
	same(t, "rule", ruleFor(t, plan, ui+"@1.0.0-a"), pins.ByManifest)
	same(t, "rule", ruleFor(t, plan, ui+"@1.0.0-b"), pins.ByManifest)
}

func TestAPinnedAndATaggedVersionSeedTheClosure(t *testing.T) {
	// Neither seed is a release, so only its pin or its tag makes it one.
	f := start(t)
	f.version("@qits/pinned", "1.0.0-a", daysAgo(400), dependencies(ui, "1.0.0-x"))
	f.version("@qits/tagged", "1.0.0-a", daysAgo(400), dependencies(ui, "main"))
	f.version("@qits/loose", "1.0.0-a", daysAgo(400), dependencies(ui, "1.0.0-z"))
	f.version(ui, "1.0.0-x", daysAgo(400))
	f.version(ui, "1.0.0-y", daysAgo(400))
	f.version(ui, "1.0.0-z", daysAgo(400))
	f.distTag("@qits/tagged", "main", "1.0.0-a")
	f.distTag(ui, "main", "1.0.0-y")

	plan := f.plan(referencing("@qits/pinned@1.0.0-a"))

	same(t, "rule", ruleFor(t, plan, ui+"@1.0.0-x"), "a dependency of @qits/pinned@1.0.0-a, which is kept")
	// The spec "main" resolves through ui's dist-tag; the edge is named first.
	same(t, "rule", ruleFor(t, plan, ui+"@1.0.0-y"), "a dependency of @qits/tagged@1.0.0-a, which is kept")
	same(t, "dead", dead(plan), []string{"@qits/loose@1.0.0-a", ui + "@1.0.0-z"})
}

// aDistTagKeepsAVersionTheWindowWouldHaveCondemned
func TestADistTagKeepsAVersion(t *testing.T) {
	f := start(t)
	f.version(ui, "0.0.1", daysAgo(600))
	f.version(ui, "0.0.2", daysAgo(600))
	f.version(ui, "2026.801.63140", daysAgo(300))
	f.version(ui, "2026.801.85149", daysAgo(200))
	tagged := f.version(ui, "2026.801.85149-main.g11111aa", daysAgo(400))
	f.version(ui, "2026.801.85149-main.g22222bb", daysAgo(400))
	f.distTag(ui, "latest", "2026.801.85149")
	f.distTag(ui, "legacy", "0.0.1")
	f.distTag(ui, "main", "2026.801.85149-main.g11111aa")

	plan := f.plan(pins.None())

	same(t, "rule", ruleFor(t, plan, ui+"@2026.801.85149-main.g11111aa"), "the main dist-tag names this version")
	same(t, "rule", ruleFor(t, plan, ui+"@0.0.1"), "the legacy dist-tag names this version") // an old release, kept by a pointer
	same(t, "rule", ruleFor(t, plan, ui+"@2026.801.85149"), "the latest dist-tag names this version")
	same(t, "dead", dead(plan), []string{ui + "@0.0.2", ui + "@2026.801.85149-main.g22222bb"})
	if _, retained := plan.Retained["file:"+tagged.TarballPath]; !retained {
		t.Error("the tagged version's tarball is not retained")
	}
}

// theBeltIsPerPackageAndOnePackagesReleasesNeverSpendAnothers
func TestTheNewestTwoAreCountedPerPackage(t *testing.T) {
	f := start(t)
	f.version("@qits/angular", "0.0.1", daysAgo(600))
	f.version(ui, "1.0.0", daysAgo(400))
	f.version(ui, "1.1.0", daysAgo(390))
	f.version(ui, "1.2.0", daysAgo(380))

	plan := f.plan(pins.None())

	same(t, "dead", dead(plan), []string{ui + "@1.0.0"})
	// A package with one release keeps it, however cold.
	same(t, "rule", ruleFor(t, plan, "@qits/angular@0.0.1"), engine.KeptRelease)
}

func TestNewerIsSemverPrecedenceNotPublishTime(t *testing.T) {
	// The oldest version by precedence was published last and read today.
	f := start(t)
	f.version(ui, "2026.801.85149", daysAgo(400))
	f.version(ui, "2026.801.63140", daysAgo(300))
	f.version(ui, "10.0.0", daysAgo(200))
	f.version(ui, "9.0.0", time.Now().Add(-7*time.Hour), published{accessed: time.Now().Add(-time.Minute)})

	plan := f.plan(pins.None())

	same(t, "dead", dead(plan), []string{ui + "@10.0.0", ui + "@9.0.0"})
}

// aVersionThatIsNotSemverIsNeverAReleaseAndAtAZeroWindowOnlyAPointerSavesIt
func TestAVersionThatIsNotSemverIsNeverARelease(t *testing.T) {
	f := start(t)
	f.version(ui, "1.0.0", daysAgo(400))
	f.version(ui, "1.1.0", daysAgo(390))
	f.version(ui, "nightly", daysAgo(1))
	cold := f.version(ui, "rolling", daysAgo(400))

	onAccessAlone := f.plan(pins.None())

	same(t, "dead", dead(onAccessAlone), []string{ui + "@nightly", ui + "@rolling"})
	same(t, "the cold one's blob", onAccessAlone.Dead[1].Blobs, blobsOf(cold))

	f.distTag(ui, "nightly", "nightly")
	pointed := f.plan(pins.None())

	same(t, "rule", ruleFor(t, pointed, ui+"@nightly"), "the nightly dist-tag names this version")
	same(t, "dead", dead(pointed), []string{ui + "@rolling"})
}

func TestLess(t *testing.T) {
	a := New(nil, settings.Settings{})
	c := func(identity string) engine.Candidate { return engine.Candidate{Identity: identity} }
	ordered := []string{
		"p@nightly", "p@rolling", // not semver: below everything, as text
		"p@0.0.1", "p@0.0.4", "p@1.0.0-2", "p@1.0.0-alpha", "p@1.0.0-rc.2", "p@1.0.0-rc.10",
		"a@1.0.0", "p@1.0.0", "p@1.0.0+build", // equal precedence: by identity
		"p@9.0.0", "p@10.0.0", "p@2026.801.63140", "p@2026.801.85149-main.g0fe7780", "p@2026.801.85149-main.g21655ba", "p@2026.801.85149",
	}
	for i := range ordered {
		for j := range ordered {
			if got := a.Less(c(ordered[i]), c(ordered[j])); got != (i < j) {
				t.Errorf("Less(%s, %s) = %v", ordered[i], ordered[j], got)
			}
		}
	}
}

// aCondemnedVersionLosesItsRowAndGainsItsTombstoneInTheSameTransaction,
// aDeadVersionIsDeletedWithItsTombstoneByTheFirstRunThatFindsIt, and the
// end-to-end case of the brief: on disk and in rows.
func TestADeadVersionIsDeletedWholeWithItsTombstone(t *testing.T) {
	f := start(t)
	doomed := f.version(ui, "1.0.0-main.gab854a1", daysAgo(400))
	kept1 := f.version(ui, "1.1.0", daysAgo(390))
	kept2 := f.version(ui, "1.2.0", daysAgo(380))
	if !f.onDisk(doomed) || doomed.TarballPath != "npm/npm/@qits/ui-components/-/ui-components-1.0.0-main.gab854a1.tgz" {
		t.Fatalf("the published tarball: %+v", doomed)
	}

	plan := f.plan(pins.None())
	same(t, "dead", dead(plan), []string{ui + "@1.0.0-main.gab854a1"})
	same(t, "rule", plan.Dead[0].Rule, "superseded and unaccessed for longer than P0D")
	applied := f.delete(plan, sixHours())

	same(t, "deleted", applied.Deleted, []engine.Identity{{Repository: "npm", Identity: ui + "@1.0.0-main.gab854a1", Rule: "superseded and unaccessed for longer than P0D"}})
	same(t, "withheld", applied.Withheld, []engine.Identity{})
	same(t, "errors", applied.Errors, []string{})
	same(t, "freed", applied.Freed, blobsOf(doomed))
	f.gone(doomed)
	f.whole(kept1)
	f.whole(kept2)

	// The packument lists the version no more, and the tarball is not served.
	if res, body := f.do("GET", npm.Mount+"/npm/"+escaped(ui), ""); res.StatusCode != 200 || strings.Contains(body, "1.0.0-main.gab854a1") || !strings.Contains(body, `"1.1.0"`) {
		t.Errorf("the packument after the delete: %d %s", res.StatusCode, body)
	}
	if res, _ := f.do("GET", npm.Mount+"/npm/"+ui+"/-/ui-components-1.0.0-main.gab854a1.tgz", ""); res.StatusCode != 404 {
		t.Errorf("the deleted tarball answers %d", res.StatusCode)
	}

	// The tombstone holds: the name may come back only with the same bytes.
	other := `{"name":"` + ui + `","versions":{"1.0.0-main.gab854a1":{"name":"` + ui + `","version":"1.0.0-main.gab854a1"}},` +
		`"_attachments":{"x.tgz":{"data":"` + base64.StdEncoding.EncodeToString([]byte("other bytes")) + `"}}}`
	if res, body := f.do("PUT", npm.Mount+"/npm/"+escaped(ui), other); res.StatusCode != 403 || !strings.Contains(body, "removed by garbage collection") {
		t.Errorf("a publish of other bytes over the tombstone: %d %s", res.StatusCode, body)
	}

	// A second run finds nothing to do.
	again := f.plan(pins.None())
	same(t, "dead again", dead(again), []string{})
	same(t, "second delete", f.delete(again, sixHours()), engine.Applied{Deleted: []engine.Identity{}, Withheld: []engine.Identity{}, Errors: []string{}, Freed: []engine.Blob{}})
}

// aCollectedVersionTakesItsContentHashRowWithItAndAKeptOneKeepsIts
func TestADeletedVersionTakesItsContentHashWithIt(t *testing.T) {
	f := start(t)
	hashA, hashB := "v1:sha256:"+strings.Repeat("a", 64), "v1:sha256:"+strings.Repeat("b", 64)
	f.version(ui, "1.0.0-main.gab854a1", daysAgo(400), published{contentHash: hashA})
	f.version(ui, "1.1.0", daysAgo(390), published{contentHash: hashB})
	lookup := func(version string) (string, bool) {
		value, found, err := contenthash.Lookup(f.ctx, f.env.Pool, "npm", contenthash.NPM, ui, version)
		if err != nil {
			t.Fatal(err)
		}
		return value, found
	}
	if v, ok := lookup("1.0.0-main.gab854a1"); !ok || v != hashA {
		t.Fatalf("the publish did not record the content hash: %q %v", v, ok)
	}

	applied := f.delete(f.plan(pins.None()), sixHours())

	same(t, "deleted", identities(applied.Deleted), []string{ui + "@1.0.0-main.gab854a1"})
	same(t, "errors", applied.Errors, []string{})
	if _, ok := lookup("1.0.0-main.gab854a1"); ok {
		t.Error("the content hash of the deleted version is still there")
	}
	if v, ok := lookup("1.1.0"); !ok || v != hashB {
		t.Error("the kept release lost its content hash")
	}
}

// aTarballInsideTheGraceWindowWithholdsTheWholeIdentityRowIntactAndNoTombstone
func TestAYoungTarballWithholdsTheWholeVersion(t *testing.T) {
	// The row is old, the bytes are young: the version stays whole, with no
	// tombstone, because it is not deleted yet.
	f := start(t)
	doomed := f.version(ui, "1.0.0-main.gab854a1", daysAgo(400), published{storedAt: time.Now().Add(-time.Hour)})
	f.version(ui, "1.1.0", daysAgo(390))
	f.version(ui, "1.2.0", daysAgo(380))

	plan := f.plan(pins.None())
	applied := f.delete(plan, sixHours())

	same(t, "deleted", applied.Deleted, []engine.Identity{})
	same(t, "withheld", identities(applied.Withheld), []string{ui + "@1.0.0-main.gab854a1"})
	same(t, "errors", applied.Errors, []string{})
	same(t, "freed", applied.Freed, []engine.Blob{})
	f.whole(doomed)

	// The stamps are read at delete time, not taken from the plan: the same
	// plan deletes once the window has passed.
	applied = f.delete(plan, engine.GraceAt(time.Now().Add(2*time.Hour), time.Hour))
	same(t, "deleted later", identities(applied.Deleted), []string{ui + "@1.0.0-main.gab854a1"})
	f.gone(doomed)
}

func TestAVersionThatBecameYoungAfterThePlanIsWithheld(t *testing.T) {
	// The plan saw an old row. Before the delete, the row's stamp is young
	// (as after a delete and a restore). The fresh stamp decides.
	f := start(t)
	doomed := f.version(ui, "1.0.0-main.gab854a1", daysAgo(400))
	plan := f.plan(pins.None())
	f.exec(`UPDATE npm_version SET created_at = now() WHERE package_name = $1`, ui)

	applied := f.delete(plan, sixHours())

	same(t, "withheld", identities(applied.Withheld), []string{ui + "@1.0.0-main.gab854a1"})
	same(t, "deleted", applied.Deleted, []engine.Identity{})
	f.whole(doomed)
}

// The brief: an identity that vanished between plan and delete is an error
// line and nothing else breaks.
func TestAVersionGoneSinceThePlanIsAnErrorLine(t *testing.T) {
	f := start(t)
	vanished := f.version(ui, "1.0.0-a", daysAgo(400))
	doomed := f.version(ui, "1.0.0-b", daysAgo(400))
	plan := f.plan(pins.None())
	same(t, "dead", dead(plan), []string{ui + "@1.0.0-a", ui + "@1.0.0-b"})
	if err := npm.Delete(f.ctx, f.env.Deps, "npm", ui, "1.0.0-a"); err != nil {
		t.Fatal(err)
	}

	applied := f.delete(plan, sixHours())

	same(t, "errors", applied.Errors, []string{ui + "@1.0.0-a: no such version row — the store moved since planning"})
	same(t, "already gone", applied.AlreadyGone, 1)
	same(t, "deleted", identities(applied.Deleted), []string{ui + "@1.0.0-b"})
	same(t, "freed", applied.Freed, blobsOf(doomed))
	f.gone(vanished)
	f.gone(doomed)
}

func TestAVersionTaggedSinceThePlanIsRefused(t *testing.T) {
	// A dist-tag put on a dead version after the plan: npm.Delete refuses
	// inside its own transaction, nothing of the version goes, and the next
	// version is still deleted.
	f := start(t)
	tagged := f.version(ui, "1.0.0-a", daysAgo(400))
	doomed := f.version(ui, "1.0.0-b", daysAgo(400))
	plan := f.plan(pins.None())
	f.distTag(ui, "main", "1.0.0-a")

	applied := f.delete(plan, sixHours())

	same(t, "errors", applied.Errors, []string{ui + "@1.0.0-a: refusing to collect " + ui +
		"@1.0.0-a — the main dist-tag names it, and a dist-tag pointing at a version the packument no longer lists is a broken package"})
	same(t, "still referenced", applied.StillReferenced, 1)
	same(t, "deleted", identities(applied.Deleted), []string{ui + "@1.0.0-b"})
	f.whole(tagged)
	f.gone(doomed)
}

// anEmptyRepositoryPlansNothingRatherThanFailing
func TestAnEmptyRepositoryPlansNothing(t *testing.T) {
	f := start(t)
	plan := f.plan(pins.None())
	same(t, "dead", plan.Dead, []engine.Dead{})
	same(t, "kept", plan.Kept, []engine.Identity{})
	same(t, "retained", plan.Retained, map[string]struct{}{})
	same(t, "delete", f.delete(plan, sixHours()), engine.Applied{Deleted: []engine.Identity{}, Withheld: []engine.Identity{}, Errors: []string{}, Freed: []engine.Blob{}})
}

// againstTheSubstratesOwnFixtureNothingDiesAndTheRetainedSetIsTheCensusSet
func TestTwoReleasesBothStayAndTheirTarballsAreRetained(t *testing.T) {
	f := start(t)
	first := f.version("@qits/thing", "1.0.0", daysAgo(400))
	second := f.version("@qits/thing", "1.1.0", daysAgo(400))

	plan := f.plan(pins.None())

	same(t, "dead", dead(plan), []string{})
	same(t, "kept", identities(plan.Kept), []string{"@qits/thing@1.0.0", "@qits/thing@1.1.0"})
	same(t, "retained", plan.Retained, blobKeys(first, second))
	same(t, "sweepable", plan.Figures("", nil).Sweepable, []engine.Blob{})
}

func TestADigestPinKeepsTheVersionThatHoldsTheBytes(t *testing.T) {
	// The digest floor is the engine's (engine.Keeps); the adapter gives it
	// the tarball's sha256 as the blob id.
	f := start(t)
	doomed := f.version(ui, "1.0.0-a", daysAgo(400))
	p := pins.None()
	p.Blobs.Add(doomed.SHA256)
	plan := f.plan(p)
	same(t, "rule", ruleFor(t, plan, ui+"@1.0.0-a"), pins.ByCI)
}

func TestOnlyNpmRepositoriesAreListed(t *testing.T) {
	// The filter on the repository type must stay. A second npm repository
	// is listed; its packages do not share a group with the first one's.
	f := start(t)
	f.version(ui, "1.0.0", daysAgo(400))
	if _, err := repositories.Ensure(f.ctx, f.env.Pool, "npm-two", "npm-packages"); err != nil {
		t.Fatal(err)
	}
	candidates, err := f.a.Enumerate(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 1 || candidates[0].Repository != "npm" || candidates[0].Group != "npm/"+ui {
		t.Errorf("candidates: %+v", candidates)
	}
	if got := f.a.Type(); got != repositories.NPMPackages {
		t.Errorf("type: %+v", got)
	}
}
