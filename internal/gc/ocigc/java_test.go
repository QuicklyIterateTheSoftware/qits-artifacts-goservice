package ocigc

import (
	"context"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/pins"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/settings"
)

// The cases of the Java OciImagesGcAdapterTest, one for one. Each case
// pushes real images through /v2/ and sets the publish times with SQL.
//
// Not ported here: anIncompletePinAggregateIsRefusedRatherThanReadAsNothingIsDeployed.
// That refusal is the engine's wiring (OwnGcStrategy.plan), not the adapter.
// The adapter's own part is TestDeleteRefusesWithoutCompletePins.

var (
	shaA = strings.Repeat("a", 40)
	shaB = strings.Repeat("b", 40)
	shaC = strings.Repeat("c", 40)
	shaD = strings.Repeat("d", 40)
)

func cdPins(image string, tags ...string) *pins.Pins {
	p := pins.None()
	p.Deployments[image] = pins.Set{}
	for _, t := range tags {
		p.Deployments[image].Add(t)
	}
	return p
}

func dockerfilePins(coordinate string) *pins.Pins {
	p := pins.None()
	p.ManifestImages.Add(coordinate)
	return p
}

func workspacePins(coordinate string) *pins.Pins {
	p := pins.None()
	p.WorkspaceLaunchImages.Add(coordinate)
	return p
}

func projectPins(coordinate string) *pins.Pins {
	p := pins.None()
	p.ProjectLaunchImages.Add(coordinate)
	return p
}

// runnerPins: qits-system's runner image pins (qits-4786).
func runnerPins(coordinate string) *pins.Pins {
	p := pins.None()
	p.RunnerImages.Add(coordinate)
	return p
}

var dead = engine.DeadUnaccessed(0)

// pushed is one tag of a case: when it was pushed and, when accessed >= 0,
// when it was last read, in days before now.
type pushed struct {
	tag            string
	days, accessed int
}

func at(tag string, days int) pushed { return pushed{tag, days, -1} }

// want is what one plan of a case must say.
type want struct {
	pins *pins.Pins
	// dead are the dead identities, sorted; nil: not checked.
	dead []string
	// kept are the kept identities, sorted; nil: not checked.
	kept []string
	// rules: identity -> the rule that decided it.
	rules map[string]string
	// retained are tags whose manifest must stay retained.
	retained []string
}

func TestJavaPlanCases(t *testing.T) {
	cases := []struct {
		java  string
		image string
		tags  []pushed
		plans []want
	}{
		{
			java: "theLastTwoCalverReleasesOfAnImageStayAndTheThirdOneAgesOut", image: "qits-stt",
			tags: []pushed{at("2026.801.85448", 400), at("2026.1201.5", 300), at("2026.802.10", 200)},
			plans: []want{{
				dead: []string{"qits-stt:2026.801.85448"},
				// 1201 is a later month than 802: a text comparison gets that wrong.
				rules: map[string]string{"qits-stt:2026.801.85448": dead, "qits-stt:2026.1201.5": KeptNewest, "qits-stt:2026.802.10": engine.KeptRelease},
			}},
		},
		{
			java: "theBeltNamesTheNewestCALVERAndNoLongerTheNewestSha", image: "qits-events",
			tags: []pushed{at("2026.903.113443", 120), at(shaA, 40)},
			plans: []want{{
				rules: map[string]string{"qits-events:2026.903.113443": KeptNewest, "qits-events:" + shaA: dead},
			}},
		},
		{
			java: "theBeltReadsTheVersionsOwnOrderAndNotTheOrderTheRowsWereWritten", image: "qits-ci",
			tags: []pushed{at("2026.1201.5", 300), at("2026.802.10", 200), at("2026.801.85448", 100)},
			plans: []want{{
				rules: map[string]string{"qits-ci:2026.1201.5": KeptNewest, "qits-ci:2026.802.10": engine.KeptRelease, "qits-ci:2026.801.85448": dead},
			}},
		},
		{
			java: "aReleasedVersionNothingHasDeployedYetIsNotSavedByItsPushOnceTheWindowIsZero", image: "qits-configuration",
			tags: []pushed{at("2026.901.10", 90), at("2026.904.35208", 0), at("2026.904.83611", 0), at("2026.904.94820", 0)},
			plans: []want{
				{
					dead: []string{"qits-configuration:2026.901.10", "qits-configuration:2026.904.35208"},
					rules: map[string]string{
						"qits-configuration:2026.904.35208": dead,
						"qits-configuration:2026.904.94820": KeptNewest,
						"qits-configuration:2026.904.83611": engine.KeptRelease,
					},
				},
				{
					pins:  cdPins("qits-configuration", "2026.904.35208"),
					rules: map[string]string{"qits-configuration:2026.904.35208": pins.ByCD},
				},
			},
		},
		{
			java: "aCalverReleaseIsKeptWhenNothingDeploysItAndEveryShaBesideItAgesOut", image: "qits-stt",
			tags: []pushed{at("2026.801.85448", 200), at(shaB, 60), at(shaC, 50)},
			plans: []want{{
				dead:     []string{"qits-stt:" + shaB, "qits-stt:" + shaC},
				rules:    map[string]string{"qits-stt:2026.801.85448": KeptNewest},
				retained: []string{"2026.801.85448"},
			}},
		},
		{
			java: "anActiveDeploymentPinKeepsItsCoordinateEvenWhenAYoungerReleaseExists", image: "qits-artifacts",
			tags: []pushed{at("2026.801.85448", 300), at("2026.802.10", 200), at("2026.803.20", 100)},
			plans: []want{{
				pins: cdPins("qits-artifacts", "2026.801.85448"),
				rules: map[string]string{
					"qits-artifacts:2026.801.85448": pins.ByCD,
					"qits-artifacts:2026.803.20":    KeptNewest,
					"qits-artifacts:2026.802.10":    engine.KeptRelease,
				},
			}},
		},
		{
			java: "aPinnedCoordinateOutlivesTheWindowWhereAnUnpinnedNeighbourDoesNot", image: "qits-artifacts",
			tags: []pushed{at(shaA, 300), at(shaB, 200), at(shaC, 100)},
			plans: []want{{
				pins:  cdPins("qits-artifacts", shaA),
				kept:  []string{"qits-artifacts:" + shaA},
				dead:  []string{"qits-artifacts:" + shaB, "qits-artifacts:" + shaC},
				rules: map[string]string{"qits-artifacts:" + shaA: pins.ByCD},
			}},
		},
		{
			java: "everyCoordinateCdPinsIsKeptUnderOneRuleAndAnythingElseIsNot", image: "qits-platform-deployments",
			tags: []pushed{at(shaA, 400), at(shaB, 300), at(shaC, 200), at(shaD, 100)},
			plans: []want{{
				pins: cdPins("qits-platform-deployments", shaA, shaB),
				rules: map[string]string{
					"qits-platform-deployments:" + shaA: pins.ByCD, "qits-platform-deployments:" + shaB: pins.ByCD,
					"qits-platform-deployments:" + shaC: dead, "qits-platform-deployments:" + shaD: dead,
				},
			}},
		},
		{
			java: "anImageADockerfileOnMainStillReferencesIsKeptUnderTheManifestRule", image: "workspace-base",
			tags: []pushed{at("2026.902.143920", 120), at("2026.903.113443", 100), at("2026.904.94820", 80)},
			plans: []want{
				{
					// Joined on the full name, with the repository.
					pins:  dockerfilePins("qits/workspace-base:2026.902.143920"),
					dead:  []string{},
					rules: map[string]string{"workspace-base:2026.902.143920": pins.ByManifest, "workspace-base:2026.904.94820": KeptNewest},
				},
				// So the keep above is the pin and not the fixture.
				{dead: []string{"workspace-base:2026.902.143920"}},
			},
		},
		{
			java: "theImageQitsWorkspacesWouldLaunchTodayIsKeptAlthoughNothingElseNamesIt", image: "workspace",
			tags: []pushed{at("2026.904.160522", 60), at("2026.904.170000", 50), at("2026.905.100000", 40)},
			plans: []want{
				{
					pins:  workspacePins("qits/workspace:2026.904.160522"),
					dead:  []string{},
					rules: map[string]string{"workspace:2026.904.160522": pins.ByWorkspaceLaunch},
				},
				{dead: []string{"workspace:2026.904.160522"}},
			},
		},
		{
			java: "theImageQitsProjectsWouldLaunchTodayIsKeptUnderItsOwnSentence", image: "project-agent",
			tags: []pushed{at("2026.903.090000", 70), at("2026.904.160152", 55), at("2026.905.110000", 45)},
			plans: []want{
				{
					pins:  projectPins("qits/project-agent:2026.903.090000"),
					dead:  []string{},
					rules: map[string]string{"project-agent:2026.903.090000": pins.ByProjectLaunch},
				},
				{dead: []string{"project-agent:2026.903.090000"}},
			},
		},
		{
			// qits-4786, no Java case: the gc deleted the runner image a target
			// was pinned to, because no pin source named runner images. With
			// no runner pin the oldest of three releases ages out (the pattern
			// of theLastTwoCalverReleasesOfAnImageStayAndTheThirdOneAgesOut);
			// qits-system's runner image pin keeps it under its own sentence.
			java: "theRunnerImageATargetIsPinnedToIsKeptAlthoughTwoNewerReleasesSitAboveIt", image: "qits-system-runner-go",
			tags: []pushed{at("2026.1222.191349", 3), at("2026.1222.200444", 2), at("2026.1222.203357", 1)},
			plans: []want{
				{
					dead: []string{"qits-system-runner-go:2026.1222.191349"},
					rules: map[string]string{
						"qits-system-runner-go:2026.1222.191349": dead,
						"qits-system-runner-go:2026.1222.200444": engine.KeptRelease,
						"qits-system-runner-go:2026.1222.203357": KeptNewest,
					},
				},
				{
					pins: runnerPins("qits/qits-system-runner-go:2026.1222.191349"),
					dead: []string{},
					kept: []string{"qits-system-runner-go:2026.1222.191349", "qits-system-runner-go:2026.1222.200444", "qits-system-runner-go:2026.1222.203357"},
					rules: map[string]string{
						"qits-system-runner-go:2026.1222.191349": pins.ByRunnerImage,
						"qits-system-runner-go:2026.1222.203357": KeptNewest,
					},
					retained: []string{"2026.1222.191349"},
				},
				// The match is on the full name: the bare image name, or the
				// same tag of another image, keeps nothing.
				{pins: runnerPins("qits-system-runner-go:2026.1222.191349"), dead: []string{"qits-system-runner-go:2026.1222.191349"}},
				{pins: runnerPins("qits/qits-system-runner:2026.1222.191349"), dead: []string{"qits-system-runner-go:2026.1222.191349"}},
			},
		},
		{
			java: "aTagNamedLatestIsAlwaysKeptHoweverColdAndHoweverManyReleasesSitAboveIt", image: "build-images/maven-base",
			tags: []pushed{at("latest", 400), at("2026.903.113443", 300), at("2026.904.94820", 200)},
			plans: []want{{
				dead:     []string{},
				rules:    map[string]string{"build-images/maven-base:latest": KeptLatest},
				retained: []string{"latest"},
			}},
		},
		{
			java: "anImageNoDeploymentEverNamedKeepsItsNewestReleaseAndDropsTheColdOnes", image: "qits-spa-home",
			tags: []pushed{at(shaA, 300), at(shaB, 200), at(shaC, 100), at("2026.903.113443", 100)},
			plans: []want{{
				kept:     []string{"qits-spa-home:2026.903.113443"},
				dead:     []string{"qits-spa-home:" + shaA, "qits-spa-home:" + shaB, "qits-spa-home:" + shaC},
				rules:    map[string]string{"qits-spa-home:2026.903.113443": KeptNewest},
				retained: []string{"2026.903.113443"},
			}},
		},
		{
			java: "anImageThatHasNeverBeenReleasedHasNoBeltAtAll", image: "qits-scratch",
			tags: []pushed{at(shaA, 300), at(shaB, 100)},
			plans: []want{{
				kept: []string{},
				dead: []string{"qits-scratch:" + shaA, "qits-scratch:" + shaB},
			}},
		},
		{
			java: "aShaTagNothingPinsGoesAtAZeroWindowHoweverRecentlyItWasPulled", image: "qits-events",
			tags: []pushed{{shaA, 300, 1}, at(shaB, 300), at(shaC, 100)},
			plans: []want{
				{
					dead:  []string{"qits-events:" + shaA, "qits-events:" + shaB, "qits-events:" + shaC},
					rules: map[string]string{"qits-events:" + shaA: dead},
				},
				{
					pins:     cdPins("qits-events", shaA),
					rules:    map[string]string{"qits-events:" + shaA: pins.ByCD},
					retained: []string{shaA},
				},
			},
		},
	}
	for _, c := range cases {
		t.Run(c.java, func(t *testing.T) {
			w := start(t)
			digests := map[string]string{}
			for _, p := range c.tags {
				digests[p.tag] = digestOf(t, w.push(c.image, p.tag))
				w.setTag(c.image, p.tag, p.days, p.accessed)
			}
			for n, wanted := range c.plans {
				p := wanted.pins
				if p == nil {
					p = pins.None()
				}
				plan := w.plan(p).plan
				if wanted.dead != nil && !equal(deadOf(plan), wanted.dead) {
					t.Errorf("plan %d: dead = %v, want %v", n, deadOf(plan), wanted.dead)
				}
				if wanted.kept != nil && !equal(named(plan.Kept), wanted.kept) {
					t.Errorf("plan %d: kept = %v, want %v", n, named(plan.Kept), wanted.kept)
				}
				for identity, rule := range wanted.rules {
					got, isDead := ruleOf(plan, identity)
					if got != rule || isDead != (rule == dead) {
						t.Errorf("plan %d: %s: rule %q (dead %v), want %q", n, identity, got, isDead, rule)
					}
				}
				for _, tag := range wanted.retained {
					if !retains(plan, digests[tag]) {
						t.Errorf("plan %d: the manifest of %s is not retained", n, tag)
					}
				}
			}
		})
	}
}

// Java: aManifestNoTagNamesDiesOnceNothingHasPulledItInsideTheWindow.
func TestJavaAManifestNoTagNamesDies(t *testing.T) {
	w := start(t)
	abandoned := w.pushUntagged("qits-events")
	current := w.push("qits-events", "2026.903.113443")
	w.exec(`update oci_manifest set created_at = now() - interval '300 days', pushed_at = now() - interval '300 days' where digest = $1`, digestOf(t, abandoned))
	w.setTag("qits-events", "2026.903.113443", 2, -1)

	plan := w.plan(pins.None()).plan
	// Only the orphan: the tagged manifest is no identity of its own.
	identity := "qits-events@" + digestOf(t, abandoned)
	if !equal(deadOf(plan), []string{identity}) || plan.Dead[0].Rule != dead {
		t.Fatalf("dead: %+v", plan.Dead)
	}
	if !strings.HasPrefix(identity, "qits-events"+DigestPrefix) {
		t.Fatalf("the identity is not spelled <image>@sha256:<hex>: %s", identity)
	}
	// blobsReleased holds the orphan, blobsRetained the current one.
	figures := plan.Figures("", nil)
	var sweepable []string
	for _, b := range figures.Sweepable {
		sweepable = append(sweepable, "sha256:"+b.ID)
	}
	if !equal(sweepable, sorted(blobsOf(t, abandoned)...)) {
		t.Fatalf("sweepable: %v, want the three blobs of the orphan", sweepable)
	}
	if retains(plan, digestOf(t, abandoned)) || !retains(plan, digestOf(t, current)) {
		t.Fatal("the wrong manifests are retained")
	}
}

// Java: aChildOfATaggedIndexIsNotACandidateOfItsOwnHoweverColdItIs.
func TestJavaAChildOfATaggedIndexIsNoCandidate(t *testing.T) {
	w := start(t)
	_, children := w.pushIndex("qits-multi", "2026.801.1")
	w.age(300 * 24 * time.Hour)

	plan := w.plan(pins.None()).plan
	if len(plan.Dead) != 0 || !equal(named(plan.Kept), []string{"qits-multi:2026.801.1"}) {
		t.Fatalf("dead %v, kept %v", deadOf(plan), named(plan.Kept))
	}
	for _, child := range children {
		for _, blob := range blobsOf(t, child) {
			if !retains(plan, blob) {
				t.Fatalf("%s of a child is not retained: the child rides on the index", blob)
			}
		}
	}
}

// Java: anIdentityWhoseBlobIsStillInsideTheGraceWindowIsWithheldWholeRowsIntact.
// In Java a blob's stored_at was immutable; the Go store has no row per blob
// and uses oci_manifest.pushed_at, which moves on every re-PUT. Tag deletions
// therefore check only max(updated_at, created_at) (see
// TestRepushedManifestDoesNotWithholdOldTags), while untagged manifests still
// honor pushed_at so an in-flight re-push is withheld whole.
func TestJavaAnIdentityWithAYoungBlobIsWithheldWhole(t *testing.T) {
	w := start(t)
	doomed := w.pushUntagged("qits-projects")
	w.age(300 * 24 * time.Hour)
	d := digestOf(t, doomed)
	w.exec(`update oci_manifest set pushed_at = now() where digest = $1`, d)

	id := "qits-projects@" + d
	r := w.plan(pins.None())
	if !equal(deadOf(r.plan), []string{id}) {
		t.Fatalf("dead: %v", deadOf(r.plan))
	}
	applied := w.delete(r, settings.DefaultGrace)
	if len(applied.Deleted) != 0 || !equal(named(applied.Withheld), []string{id}) {
		t.Fatalf("deleted %v, withheld %v", named(applied.Deleted), named(applied.Withheld))
	}
	// Withheld is not an error: it is the window working.
	if len(applied.Errors) != 0 || len(applied.Freed) != 0 {
		t.Fatalf("errors %v, freed %v", applied.Errors, applied.Freed)
	}
	if !w.manifestRow("qits-projects", d) || !w.revisionLinked("qits-projects", d) {
		t.Fatal("the withheld manifest is gone")
	}
	grace := engine.GraceAt(time.Now(), settings.DefaultGrace)
	if f := r.plan.Figures("", &grace); len(f.Sweepable) != 0 || len(f.Withheld) == 0 {
		t.Fatalf("figures: sweepable=%+v withheld=%+v", f.Sweepable, f.Withheld)
	}
}

// Java: aRepositoryWithNoOciContentPlansNothingRatherThanFailing.
func TestJavaARepositoryWithNoContentPlansNothing(t *testing.T) {
	w := start(t)
	r := w.plan(pins.None())
	if len(r.plan.Dead) != 0 || len(r.plan.Kept) != 0 || len(r.plan.Retained) != 0 {
		t.Fatalf("plan: %+v", r.plan)
	}
	applied := w.delete(r, settings.DefaultGrace)
	if len(applied.Deleted)+len(applied.Withheld)+len(applied.Errors)+len(applied.Freed) != 0 {
		t.Fatalf("applied: %+v", applied)
	}
}

// Java: againstTheSubstratesOwnFixtureBothUnnamedTagsGoAndTheirManifestsWaitForTheNextRun
// and aDeadTagIsDeletedByTheFirstRunThatFindsIt. The fixture: alpha:v1 and
// alpha:v2, two images that share a layer.
func TestJavaBothUnnamedTagsGoAndTheirManifestsWait(t *testing.T) {
	w := start(t)
	shared := w.push("alpha", "v1")
	sharedLayers, _ := shared.Layers()
	second := w.pushWithLayer("alpha", "v2", sharedLayers[0])
	w.age(30 * 24 * time.Hour)

	r := w.plan(pins.None())
	if !equal(deadOf(r.plan), []string{"alpha:v1", "alpha:v2"}) || len(r.plan.Kept) != 0 {
		t.Fatalf("dead %v, kept %v", deadOf(r.plan), named(r.plan.Kept))
	}
	for _, d := range r.plan.Dead {
		if d.Rule != dead {
			t.Fatalf("rule: %q", d.Rule)
		}
	}
	// Every blob the two tags reach is held by their manifests: a dead tag
	// frees nothing in the run that removes it.
	if f := r.plan.Figures("", nil); len(f.Sweepable) != 0 {
		t.Fatalf("sweepable: %+v", f.Sweepable)
	}
	applied := w.delete(r, settings.DefaultGrace)
	if !equal(named(applied.Deleted), []string{"alpha:v1", "alpha:v2"}) || len(applied.Withheld)+len(applied.Errors)+len(applied.Freed) != 0 {
		t.Fatalf("applied: %+v", applied)
	}
	if _, ok := w.tagRow("alpha", "v1"); ok || w.tagOnDisk("alpha", "v1") {
		t.Fatal("alpha:v1 is still there")
	}
	// The manifests are the next run's candidates, not this one's.
	ms, err := w.g.Manifests(context.Background(), "qits", "alpha")
	if err != nil || len(ms) != 2 {
		t.Fatalf("manifests: %d %v", len(ms), err)
	}
	for _, blob := range append(blobsOf(t, shared), blobsOf(t, second)...) {
		if !w.onDisk(blob) {
			t.Fatalf("%s left the volume in the run that removed its tag", blob)
		}
	}
}
