package daemonsgc

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/daemons"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/pins"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/settings"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const (
	repo = daemons.Repository
	ci   = "qits-ci-daemon"
	// cli is the daemon the CI ladder says nothing about.
	cli = "qits-platform-access-cli"
)

var adopted = strings.Repeat("f", 64)

// fixture is a running service with the adapter of one run.
type fixture struct {
	t   *testing.T
	env *testkit.Env
	ci  string
	a   *Adapter
}

func start(t *testing.T) *fixture {
	t.Helper()
	env := testkit.Start(t, testkit.Options{Families: []app.Family{repositories.Family(), daemons.Family()}})
	return &fixture{t, env, env.Idp.CIRun(t), New(env.Deps, settings.Defaults(testkit.Domain))}
}

// never: the binary was never read.
const never = -1

// publish publishes one binary through the real route with a CI-run token
// and returns its sha256. Then it sets the times no route can set: published
// and stored publishedDays ago, last read accessedDays ago (never: not read).
func (f *fixture) publish(name, version string, publishedDays, accessedDays int) string {
	f.t.Helper()
	body := []byte("#!/bin/sh\n# " + name + " " + version + "\n")
	if status := f.put(name, version, body); status != 201 {
		f.t.Fatalf("publish %s@%s: %d", name, version, status)
	}
	ctx := context.Background()
	ago := func(days int) time.Time { return time.Now().Add(-time.Duration(days) * 24 * time.Hour) }
	var accessed *time.Time
	if accessedDays != never {
		at := ago(accessedDays)
		accessed = &at
	}
	if _, err := f.env.Pool.Exec(ctx, `UPDATE daemons_binary SET published_at = $1, accessed_at = $2 WHERE name = $3 AND version = $4`,
		ago(publishedDays), accessed, name, version); err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.env.Pool.Exec(ctx, `UPDATE stored_file SET stored_at = $1 WHERE path = (SELECT path FROM daemons_binary WHERE name = $2 AND version = $3)`,
		ago(publishedDays), name, version); err != nil {
		f.t.Fatal(err)
	}
	e, ok, err := daemons.Find(ctx, f.env.Pool, repo, name, version)
	if err != nil || !ok {
		f.t.Fatalf("find %s@%s: %v %v", name, version, ok, err)
	}
	return e.SHA256
}

func (f *fixture) put(name, version string, body []byte) int {
	f.t.Helper()
	req, err := http.NewRequest("PUT", f.env.URL+daemons.Mount+"/"+name+"/"+version, bytes.NewReader(body))
	if err != nil {
		f.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+f.ci)
	res, _ := f.env.Do(f.t, req)
	return res.StatusCode
}

func (f *fixture) status(name, version string) int {
	f.t.Helper()
	res, _ := f.env.Request(f.t, "GET", daemons.Mount+"/"+name+"/"+version, f.env.Idp.Agent(f.t), "")
	return res.StatusCode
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

// entry returns the stored row of a version, and whether it is there.
func (f *fixture) entry(name, version string) (daemons.Entry, bool) {
	f.t.Helper()
	e, ok, err := daemons.Find(context.Background(), f.env.Pool, repo, name, version)
	if err != nil {
		f.t.Fatal(err)
	}
	return e, ok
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

// ladder is the pins of a run in which the CI names these rungs.
func ladder(daemon string, versions ...string) *pins.Pins {
	p := pins.None()
	p.DaemonName = daemon
	for _, v := range versions {
		p.DaemonVersions.Add(v)
	}
	return p
}

// carrying is the pins of a run in which a coordinate on main carries these
// daemons. The ladder is empty, so a keep can only be the carrier's.
func carrying(identities ...string) *pins.Pins {
	p := pins.None()
	for _, identity := range identities {
		p.DaemonDependencies.Add(identity)
	}
	return p
}

func identities(list []engine.Identity) []string {
	out := []string{}
	for _, i := range list {
		out = append(out, i.Identity)
	}
	return out
}

func dead(plan engine.Plan) []string {
	out := []string{}
	for _, d := range plan.Dead {
		out = append(out, d.Identity.Identity)
	}
	return out
}

func rules(plan engine.Plan) map[string]string {
	out := map[string]string{}
	for _, k := range plan.Kept {
		out[k.Identity] = k.Rule
	}
	return out
}

// nothingYoung is a grace window that withholds nothing published before now.
func nothingYoung() engine.Grace { return engine.GraceAt(time.Now(), 0) }

const deadRule = "superseded and unaccessed for longer than P0D"

type row struct {
	name, version           string
	publishedDays, accessed int
}

// TestPlans ports the planning cases of DaemonBinariesGcAdapterTest. The
// name of each case is the name of the Java test.
func TestPlans(t *testing.T) {
	// digestOf marks a pin that names the bytes of a version, not its text.
	type digestOf struct{ name, version string }
	for _, c := range []struct {
		name     string
		rows     []row
		pins     *pins.Pins
		digest   *digestOf
		wantDead []string
		// wantKept: identity -> rule, for the keeps the Java case asserts.
		wantKept map[string]string
	}{
		{
			name: "theLastTwoVersionsOfADaemonStayAndTheOlderOnesAgeOut",
			rows: []row{{ci, "2026.601.10", 400, never}, {ci, "2026.701.20", 300, never}, {ci, "2026.801.30", 200, never}},
			pins: pins.None(), wantDead: []string{ci + "@2026.601.10"},
			wantKept: map[string]string{ci + "@2026.701.20": engine.KeptRelease, ci + "@2026.801.30": engine.KeptRelease},
		},
		{
			name: "anAdoptedDigestVersionRanksBelowEveryCalverRatherThanAboveThem",
			rows: []row{{ci, adopted, 400, never}, {ci, "2026.701.20", 300, never}, {ci, "2026.801.30", 200, never}},
			pins: pins.None(), wantDead: []string{ci + "@" + adopted},
		},
		{
			name: "bothRungsOfTheCiLadderAreKeptHoweverFarDownTheBeltTheySit",
			rows: []row{{ci, "2026.501.1", 500, never}, {ci, "2026.502.2", 450, never}, {ci, "2026.801.30", 200, never}, {ci, "2026.802.40", 100, never}},
			pins: ladder(ci, "2026.501.1", "2026.502.2"), wantDead: []string{},
			wantKept: map[string]string{ci + "@2026.501.1": pins.ByCI, ci + "@2026.502.2": pins.ByCI, ci + "@2026.802.40": engine.KeptRelease},
		},
		{
			// The first half of aDaemonACarrierCoordinatePins...: without the
			// pin the belt spends the third version.
			name: "aDaemonACarrierCoordinatePinsSurvivesAVersionTheBeltWouldHaveSpent (no pin)",
			rows: []row{{cli, "2026.901.10", 400, never}, {cli, "2026.917.20", 200, never}, {cli, "2026.918.30", 100, never}},
			pins: pins.None(), wantDead: []string{cli + "@2026.901.10"},
		},
		{
			name: "aDaemonACarrierCoordinatePinsSurvivesAVersionTheBeltWouldHaveSpent",
			rows: []row{{cli, "2026.901.10", 400, never}, {cli, "2026.917.20", 200, never}, {cli, "2026.918.30", 100, never}},
			pins: carrying(cli + "@2026.901.10"), wantDead: []string{},
			wantKept: map[string]string{cli + "@2026.901.10": pins.ByCarriedDaemon, cli + "@2026.918.30": engine.KeptRelease},
		},
		{
			name: "aCarrierPinForOneDaemonSaysNothingAboutAnotherDaemonsIdenticalVersion",
			rows: []row{{ci, "2026.901.10", 400, never}, {ci, "2026.917.20", 200, never}, {ci, "2026.918.30", 100, never}},
			pins: carrying(cli + "@2026.901.10"), wantDead: []string{ci + "@2026.901.10"},
		},
		{
			name: "theLadderAnswersForItsOwnRungEvenWhenACarrierPinsTheSameVersion",
			rows: []row{{ci, "2026.901.10", 400, never}, {ci, "2026.917.20", 200, never}, {ci, "2026.918.30", 100, never}},
			pins: func() *pins.Pins {
				p := ladder(ci, "2026.901.10")
				p.DaemonDependencies.Add(ci + "@2026.901.10")
				return p
			}(),
			wantDead: []string{}, wantKept: map[string]string{ci + "@2026.901.10": pins.ByCI},
		},
		{
			// The digest floor is the engine's (engine.Keeps): the ladder
			// names bytes, and the row that holds them is kept.
			name: "aPinSpelledAsADigestKeepsWhicheverRowNamesThoseBytes",
			rows: []row{{ci, "2026.501.1", 500, never}, {ci, "2026.801.30", 200, never}, {ci, "2026.802.40", 100, never}},
			pins: ladder(ci), digest: &digestOf{ci, "2026.501.1"}, wantDead: []string{},
			wantKept: map[string]string{ci + "@2026.501.1": pins.ByCI},
		},
		{
			name: "aDaemonNobodyLaunchesIsNotSavedByAnotherDaemonsReleases",
			rows: []row{{ci, "2026.601.10", 400, never}, {ci, "2026.701.20", 300, never}, {"qits-workspace-daemon", "2026.101.1", 600, never}},
			pins: pins.None(), wantDead: []string{},
			wantKept: map[string]string{"qits-workspace-daemon@2026.101.1": engine.KeptRelease},
		},
		{
			// First half: a read yesterday keeps nothing at a zero window.
			name: "aDownloadYesterdayIsNoLongerAKeepAndTheLadderIsWhatSpeaksForAnOldRung (no pin)",
			rows: []row{{ci, "2026.501.1", 500, 1}, {ci, "2026.502.2", 500, never}, {ci, "2026.801.30", 200, never}, {ci, "2026.802.40", 100, never}},
			pins: pins.None(), wantDead: []string{ci + "@2026.501.1", ci + "@2026.502.2"},
		},
		{
			name: "aDownloadYesterdayIsNoLongerAKeepAndTheLadderIsWhatSpeaksForAnOldRung",
			rows: []row{{ci, "2026.501.1", 500, 1}, {ci, "2026.502.2", 500, never}, {ci, "2026.801.30", 200, never}, {ci, "2026.802.40", 100, never}},
			pins: ladder(ci, "2026.501.1"), wantDead: []string{ci + "@2026.502.2"},
			wantKept: map[string]string{ci + "@2026.501.1": pins.ByCI},
		},
		{
			name: "aFreshlyPublishedVersionNobodyHasDownloadedYetReadsAsYoungRatherThanAsNeverRead",
			rows: []row{{ci, "2026.601.10", 400, never}, {ci, "2026.701.20", 300, never}, {ci, "2026.803.50", 0, never}},
			pins: pins.None(), wantDead: []string{ci + "@2026.601.10"},
			wantKept: map[string]string{ci + "@2026.803.50": engine.KeptRelease},
		},
		{
			name: "anEmptyRepositoryPlansNothingRatherThanFailing",
			pins: pins.None(), wantDead: []string{}, wantKept: map[string]string{},
		},
		{
			// Not in the Java test: a version that is neither a digest nor a
			// calver ranks between them, and a ladder for another daemon
			// keeps nothing here.
			name: "a version of another shape ranks between a digest and a calver",
			rows: []row{{ci, adopted, 400, never}, {ci, "v1.2.3", 50, never}, {ci, "2026.701.20", 300, never}, {ci, "2026.801.30", 200, never}},
			pins: ladder(cli, "v1.2.3", adopted), wantDead: []string{ci + "@" + adopted, ci + "@v1.2.3"},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := start(t)
			digests := map[string]string{}
			for _, r := range c.rows {
				digests[r.name+at+r.version] = f.publish(r.name, r.version, r.publishedDays, r.accessed)
			}
			if c.digest != nil {
				c.pins.Blobs.Add(digests[c.digest.name+at+c.digest.version])
			}
			plan := f.plan(c.pins)
			if got := dead(plan); !reflect.DeepEqual(got, c.wantDead) {
				t.Fatalf("dead = %v, want %v (kept %v)", got, c.wantDead, plan.Kept)
			}
			if len(plan.Dead)+len(plan.Kept) != len(c.rows) {
				t.Errorf("%d dead and %d kept of %d rows", len(plan.Dead), len(plan.Kept), len(c.rows))
			}
			kept := rules(plan)
			for identity, rule := range c.wantKept {
				if kept[identity] != rule {
					t.Errorf("%s kept by %q, want %q", identity, kept[identity], rule)
				}
			}
			for _, d := range plan.Dead {
				// One version, one binary: no closure here.
				if d.Rule != deadRule || d.Repository != repo || len(d.Blobs) != 1 || d.Blobs[0].ID != digests[d.Identity.Identity] {
					t.Errorf("dead = %+v", d)
				}
				if _, retained := plan.Retained[d.Blobs[0].Key]; retained {
					t.Errorf("the file of %s is retained", d.Identity.Identity)
				}
			}
		})
	}
}

// DaemonBinariesGcAdapterTest.anIncompletePinAggregateIsRefusedRatherThanReadAsNothingIsPinned
// is a rule of the planner (OwnGcStrategy.plan), not of this adapter: the
// adapter never sees incomplete pins. What the adapter owes that rule is
// that it reads the pins, and it does on every candidate.

func TestNames(t *testing.T) {
	a := New(nil, settings.Settings{})
	if Strategy != "DaemonBinariesGcStrategy" || Note != "" || a.Type() != repositories.DaemonBinaries {
		t.Errorf("strategy %q, note %q, type %v", Strategy, Note, a.Type())
	}
	if pins.ByCarriedDaemon != "a daemon binary carried by a coordinate a repository manifest on main references (qits-platform-maintenance dependency pins)" ||
		pins.ByCI != "pinned by qits-ci daemon ladder" {
		t.Error("the rule sentences moved")
	}
}

// The facts of an identity, as DaemonBinariesGcAdapter.enumerate builds them.
func TestEnumerate(t *testing.T) {
	f := start(t)
	digest := f.publish(ci, "2026.601.10", 400, 3)
	f.publish(ci, "2026.701.20", 300, never)
	candidates, err := f.a.Enumerate(context.Background())
	if err != nil || len(candidates) != 2 {
		t.Fatalf("candidates = %+v, %v", candidates, err)
	}
	for _, c := range candidates {
		e, _ := f.entry(ci, versionOf(c.Identity))
		if c.Repository != repo || c.Group != repo+"/"+ci || !c.Released || !c.StampedAt.Equal(e.PublishedAt) || c.LastAccessAt.IsZero() {
			t.Errorf("candidate = %+v", c)
		}
		if len(c.Blobs) != 1 || c.Blobs[0].Key != "file:"+e.Path || c.Blobs[0].ID != e.SHA256 || c.Blobs[0].Size != e.SizeBytes ||
			c.Blobs[0].StoredAt.IsZero() || !f.onDisk(e.Path) {
			t.Errorf("blobs = %+v", c.Blobs)
		}
		switch c.Identity {
		case ci + "@2026.601.10": // read after the publish: the read counts
			if c.Blobs[0].ID != digest || e.AccessedAt == nil || !c.LastAccessAt.Equal(*e.AccessedAt) || !c.LastAccessAt.After(c.StampedAt) {
				t.Errorf("last access of a read version: %+v", c)
			}
		case ci + "@2026.701.20": // never read: the publish counts
			if !c.LastAccessAt.Equal(e.PublishedAt) {
				t.Errorf("last access of an unread version: %+v", c)
			}
		default:
			t.Errorf("identity %q", c.Identity)
		}
	}
	// A read before the publish time does not move the last access back.
	if _, err := f.env.Pool.Exec(context.Background(), `UPDATE daemons_binary SET accessed_at = published_at - interval '1 day'`); err != nil {
		t.Fatal(err)
	}
	candidates, _ = f.a.Enumerate(context.Background())
	for _, c := range candidates {
		if !c.LastAccessAt.Equal(c.StampedAt) {
			t.Errorf("last access before the publish: %+v", c)
		}
	}
}

// DaemonBinariesGcAdapter.BY_VERSION and byAge.
func TestOrder(t *testing.T) {
	a := New(nil, settings.Settings{})
	order := []string{
		"d@" + strings.Repeat("0", 64), "d@" + adopted, // rank 0: by text
		"d@", "d@1.2.3", "d@2026.1.x", "d@20260.1.1", "d@" + strings.ToUpper(adopted), "d@latest", "d@v2026.1.1", // rank 1: by text
		"d@2025.1231.235959", "d@2026.101.5", "d@2026.101.10", "d@2026.0102.1", "d@2026.919.80759", "d@2026.1002.102845", // rank 2: by numbers
		"d@2026.1002.99999999999999999999999",
		"e@2026.1002.99999999999999999999999",
	}
	for i := range order {
		for j := range order {
			x, y := engine.Candidate{Identity: order[i]}, engine.Candidate{Identity: order[j]}
			if got := a.Less(x, y); got != (i < j) {
				t.Errorf("Less(%s, %s) = %v", order[i], order[j], got)
			}
		}
	}
	// Equal numbers are equal versions, whatever the zeros in front.
	if compareVersions("2026.0101.5", "2026.101.05") != 0 {
		t.Error("leading zeros change the order")
	}
	// The version is what follows the first "@".
	if name, version, ok := split("d@1@2"); name != "d" || version != "1@2" || !ok || versionOf("d@1@2") != "1@2" {
		t.Error("the identity is not cut at the first @")
	}
}

// DaemonBinariesGcAdapterTest.aCondemnedVersionLosesItsRowThroughTheFunnelAndGainsNoTombstone,
// and the end-to-end proof: published through the real route, planned with
// pins, deleted, then checked on disk and in the rows.
func TestCondemnedVersionLosesItsRowAndItsFileAndGainsNoTombstone(t *testing.T) {
	f := start(t)
	for i, version := range []string{"2026.501.1", "2026.601.10", "2026.701.20", "2026.801.30"} {
		f.publish(ci, version, 500-100*i, never)
		f.publish(cli, version, 500-100*i, never)
	}
	p := ladder(ci, "2026.501.1")
	p.DaemonDependencies.Add(cli + "@2026.601.10")
	plan := f.plan(p)
	wantDead := []string{ci + "@2026.601.10", cli + "@2026.501.1"}
	if !reflect.DeepEqual(dead(plan), wantDead) {
		t.Fatalf("dead = %v", dead(plan))
	}
	paths := map[string]string{}
	for _, name := range []string{ci, cli} {
		for _, version := range []string{"2026.501.1", "2026.601.10", "2026.701.20", "2026.801.30"} {
			e, _ := f.entry(name, version)
			paths[name+at+version] = e.Path
		}
	}

	applied := f.apply(plan, nothingYoung())
	if !reflect.DeepEqual(identities(applied.Deleted), wantDead) || len(applied.Errors) != 0 || len(applied.Withheld) != 0 || applied.AlreadyGone != 0 {
		t.Fatalf("applied = %+v", applied)
	}
	if !reflect.DeepEqual(applied.Freed, []engine.Blob{plan.Dead[0].Blobs[0], plan.Dead[1].Blobs[0]}) {
		t.Errorf("freed = %+v", applied.Freed)
	}
	for identity, path := range paths {
		name, version, _ := split(identity)
		_, stored := f.entry(name, version)
		rows := f.count(`SELECT count(*) FROM stored_file WHERE path = $1`, path)
		gone := identity == wantDead[0] || identity == wantDead[1]
		if stored == gone || f.onDisk(path) == gone || (rows == 1) == gone {
			t.Errorf("%s: row %v, file row %d, on disk %v; deleted = %v", identity, stored, rows, f.onDisk(path), gone)
		}
		want := 200
		if gone {
			want = 404
		}
		if got := f.status(name, version); got != want {
			t.Errorf("GET %s answers %d, want %d", identity, got, want)
		}
	}
	// The next run finds nothing to do.
	if again := f.plan(p); len(again.Dead) != 0 || len(again.Kept) != 6 {
		t.Errorf("the next plan: %+v", again)
	}
	// No tombstone: the version may be published again, and a version that
	// is there may not.
	if status := f.put(ci, "2026.601.10", []byte("released again")); status != 201 {
		t.Errorf("a publish of the deleted version answers %d", status)
	}
	if status := f.put(ci, "2026.701.20", []byte("released again")); status != 409 {
		t.Errorf("a publish of a stored version answers %d", status)
	}
}

// DaemonBinariesGcAdapterTest.aBinaryStillInsideTheGraceWindowWithholdsTheWholeIdentityRowIntact,
// with both clocks: the file's and the row's.
func TestGraceWithholdsAYoungBinaryWhole(t *testing.T) {
	f := start(t)
	ctx := context.Background()
	f.publish(ci, "2026.501.1", 500, never)
	f.publish(ci, "2026.502.2", 450, never)
	f.publish(ci, "2026.601.10", 400, never)
	f.publish(ci, "2026.701.20", 300, never)
	f.publish(ci, "2026.801.30", 200, never)
	// One binary has young bytes under an old row.
	if _, err := f.env.Pool.Exec(ctx, `UPDATE stored_file SET stored_at = now() - interval '1 hour' WHERE path LIKE '%/2026.501.1'`); err != nil {
		t.Fatal(err)
	}
	plan := f.plan(pins.None())
	if want := []string{ci + "@2026.501.1", ci + "@2026.502.2", ci + "@2026.601.10"}; !reflect.DeepEqual(dead(plan), want) {
		t.Fatalf("dead = %v", dead(plan))
	}
	// One turns young by its row after the plan: the delete reads the stamps again.
	if _, err := f.env.Pool.Exec(ctx, `UPDATE daemons_binary SET published_at = now() - interval '1 hour' WHERE version = '2026.502.2'`); err != nil {
		t.Fatal(err)
	}

	applied := f.apply(plan, engine.GraceAt(time.Now(), settings.DefaultGrace))
	if !reflect.DeepEqual(identities(applied.Withheld), []string{ci + "@2026.501.1", ci + "@2026.502.2"}) ||
		!reflect.DeepEqual(identities(applied.Deleted), []string{ci + "@2026.601.10"}) || len(applied.Errors) != 0 || len(applied.Freed) != 1 {
		t.Fatalf("applied = %+v", applied)
	}
	for _, version := range []string{"2026.501.1", "2026.502.2"} {
		e, ok := f.entry(ci, version)
		if !ok || !f.onDisk(e.Path) || f.count(`SELECT count(*) FROM stored_file WHERE path = $1`, e.Path) != 1 || f.status(ci, version) != 200 {
			t.Errorf("the withheld %s is not whole", version)
		}
	}
	if _, ok := f.entry(ci, "2026.601.10"); ok {
		t.Error("the old binary stays")
	}
}

// A binary that went between the plan and the delete is one error line; the
// rest of the plan is deleted.
func TestBinaryThatVanishedIsAnErrorLine(t *testing.T) {
	f := start(t)
	f.publish(ci, "2026.501.1", 500, never)
	f.publish(ci, "2026.601.10", 400, never)
	f.publish(ci, "2026.701.20", 300, never)
	f.publish(ci, "2026.801.30", 200, never)
	plan := f.plan(pins.None())
	if ok, err := daemons.Delete(context.Background(), f.env.Deps, repo, ci, "2026.501.1"); err != nil || !ok {
		t.Fatal(ok, err)
	}
	plan.Dead = append(plan.Dead, engine.Dead{Identity: engine.Identity{Repository: repo, Identity: "no-separator"}})

	applied := f.apply(plan, nothingYoung())
	want := []string{
		ci + "@2026.501.1: no such daemon row \u2014 the store moved since planning",
		"no-separator: not a <name>@<version> identity",
	}
	if !reflect.DeepEqual(applied.Errors, want) || applied.AlreadyGone != 1 ||
		!reflect.DeepEqual(identities(applied.Deleted), []string{ci + "@2026.601.10"}) || len(applied.Withheld) != 0 {
		t.Errorf("applied = %+v", applied)
	}
	if got := goneAtDelete(ci, "1.0"); got != "no such daemon binary "+ci+"@1.0 to collect \u2014 the store moved since the plan was computed" {
		t.Errorf("goneAtDelete = %q", got)
	}
}

// DaemonBinariesGcAdapterTest.theRowLessLegacyBlobsStayOutOfReachBecauseNoIdentityEverNamedThem.
// In this store a file without a row is not served and is no identity, so
// no plan names it and no delete touches it.
func TestFileWithoutARowStaysOutOfReach(t *testing.T) {
	f := start(t)
	f.publish(ci, "2026.601.10", 400, never)
	f.publish(ci, "2026.701.20", 300, never)
	f.publish(ci, "2026.801.30", 200, never)
	e, _ := f.entry(ci, "2026.801.30")
	stray := filepath.Join(filepath.Dir(e.Path), "2026.101.1")
	if err := os.WriteFile(filepath.Join(f.env.Data, stray), []byte("a binary no row names"), 0o644); err != nil {
		t.Fatal(err)
	}
	plan := f.plan(pins.None())
	if !reflect.DeepEqual(dead(plan), []string{ci + "@2026.601.10"}) || len(plan.Kept) != 2 {
		t.Fatalf("plan = %+v", plan)
	}
	for _, d := range plan.Dead {
		if strings.Contains(fmt.Sprint(d.Blobs), stray) {
			t.Error("the plan names the stray file")
		}
	}
	if _, retained := plan.Retained["file:"+stray]; retained {
		t.Error("the plan retains the stray file")
	}
	f.apply(plan, nothingYoung())
	if !f.onDisk(stray) || !f.onDisk(e.Path) {
		t.Error("a delete touched a file it does not own")
	}
}

// The last check runs under the lock of the file's row (daemons.DeleteIf): a
// refusal there deletes nothing.
func TestDeleteIf(t *testing.T) {
	f := start(t)
	ctx := context.Background()
	f.publish(ci, "2026.601.10", 400, never)
	before, _ := f.entry(ci, "2026.601.10")
	var seen daemons.Entry
	deleted, err := daemons.DeleteIf(ctx, f.env.Deps, repo, ci, "2026.601.10", func(e daemons.Entry) error { seen = e; return errYoung })
	if err != errYoung || deleted || seen.Path != before.Path || !seen.PublishedAt.Equal(before.PublishedAt) || seen.StoredAt.IsZero() || !f.onDisk(before.Path) {
		t.Fatalf("a refused delete: %v %v, saw %+v", deleted, err, seen)
	}
	if _, ok := f.entry(ci, "2026.601.10"); !ok {
		t.Fatal("the row went with a refused delete")
	}
	if deleted, err := daemons.DeleteIf(ctx, f.env.Deps, repo, ci, "9.9.9", nil); deleted || err != nil {
		t.Errorf("an unknown version: %v %v", deleted, err)
	}
	if deleted, err := daemons.DeleteIf(ctx, f.env.Deps, repo, ci, "2026.601.10", nil); !deleted || err != nil || f.onDisk(before.Path) {
		t.Errorf("a delete: %v %v", deleted, err)
	}
	if _, ok := f.entry(ci, "2026.601.10"); ok {
		t.Error("the row stays")
	}
}

// Delete is called on every sweep, also with nothing dead.
func TestDeleteWithNothingDead(t *testing.T) {
	f := start(t)
	applied := f.apply(engine.NothingDies(), nothingYoung())
	if applied.Deleted == nil || applied.Withheld == nil || applied.Errors == nil || len(applied.Deleted)+len(applied.Withheld)+len(applied.Errors)+len(applied.Freed) != 0 {
		t.Errorf("applied = %+v", applied)
	}
}
