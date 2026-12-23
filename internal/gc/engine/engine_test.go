package engine

import (
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

// Ports of the Java OwnArtifactsStrategyTest and GcScopedPlanTest.

var (
	now    = time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC)
	window = 90 * 24 * time.Hour
)

func daysAgo(days int) time.Time { return now.Add(-time.Duration(days) * 24 * time.Hour) }

// fake is the test's candidate list (FakeGcTypeAdapter): the order of age is
// the order of insertion, or its reverse.
type fake struct {
	candidates  []Candidate
	newestFirst bool
}

func (f *fake) add(identity, group string, released bool, lastAccess time.Time, blobs ...string) *fake {
	return f.addIn("repo", identity, group, released, lastAccess, blobs...)
}

func (f *fake) addIn(repository, identity, group string, released bool, lastAccess time.Time, blobs ...string) *fake {
	c := Candidate{Repository: repository, Identity: identity, Group: group, Released: released, LastAccessAt: lastAccess}
	for _, b := range blobs {
		c.Blobs = append(c.Blobs, Blob{Key: b, ID: b, Size: 1})
	}
	f.candidates = append(f.candidates, c)
	return f
}

func (f *fake) less(a, b Candidate) bool {
	index := func(c Candidate) int {
		for i, x := range f.candidates {
			if x.Identity == c.Identity {
				return i
			}
		}
		return -1
	}
	if f.newestFirst {
		return index(a) > index(b)
	}
	return index(a) < index(b)
}

func (f *fake) plan(w time.Duration, keeps Pinned) Plan {
	return OwnPlan(f.less, f.candidates, w, now, keeps, nil)
}

func dead(p Plan) []string {
	out := []string{}
	for _, d := range p.Dead {
		out = append(out, d.Identity.Identity)
	}
	return out
}

func kept(p Plan) []string {
	out := []string{}
	for _, k := range p.Kept {
		out = append(out, k.Identity)
	}
	return out
}

func ruleFor(p Plan, identity string) string {
	for _, k := range p.Kept {
		if k.Identity == identity {
			return k.Rule
		}
	}
	for _, d := range p.Dead {
		if d.Identity.Identity == identity {
			return d.Rule
		}
	}
	return ""
}

func keys(blobs []Blob) []string {
	out := []string{}
	for _, b := range blobs {
		out = append(out, b.Key)
	}
	sort.Strings(out)
	return out
}

func retained(p Plan) []string {
	out := []string{}
	for k := range p.Retained {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func want(t *testing.T, what string, got, wanted any) {
	t.Helper()
	if !reflect.DeepEqual(got, wanted) {
		t.Errorf("%s: got %v, want %v", what, got, wanted)
	}
}

func TestTheLastTwoReleasesOfAGroupSurviveAnyAgeAndTheThirdOneDoesNot(t *testing.T) {
	f := (&fake{}).
		add("@qits/ui@0.0.1", "@qits/ui", true, daysAgo(400), "v1").
		add("@qits/ui@0.0.2", "@qits/ui", true, daysAgo(380), "v2").
		add("@qits/ui@0.0.3", "@qits/ui", true, daysAgo(360), "v3")
	p := f.plan(window, None)
	want(t, "dead", dead(p), []string{"@qits/ui@0.0.1"})
	want(t, "kept", kept(p), []string{"@qits/ui@0.0.2", "@qits/ui@0.0.3"})
	want(t, "rule", p.Kept[0].Rule, KeptRelease)
	want(t, "released", keys(p.Figures("", nil).Sweepable), []string{"v1"})
	want(t, "retained", retained(p), []string{"v2", "v3"})
}

func TestAnOlderReleaseStillBeingInstalledSurvivesOnUse(t *testing.T) {
	f := (&fake{}).
		add("@qits/ui@0.0.1", "@qits/ui", true, daysAgo(7), "v1").
		add("@qits/ui@0.0.2", "@qits/ui", true, daysAgo(380), "v2").
		add("@qits/ui@0.0.3", "@qits/ui", true, daysAgo(360), "v3")
	p := f.plan(window, None)
	want(t, "dead", dead(p), []string{})
	want(t, "rule", ruleFor(p, "@qits/ui@0.0.1"), "accessed inside the P90D window")
}

func TestTheBeltIsCountedPerIdentityGroup(t *testing.T) {
	f := (&fake{}).
		add("@qits/ui@1.0.0", "@qits/ui", true, daysAgo(400), "a").
		add("@qits/ui@1.1.0", "@qits/ui", true, daysAgo(390), "b").
		add("@qits/angular@0.0.1", "@qits/angular", true, daysAgo(500), "c")
	p := f.plan(window, None)
	want(t, "dead", dead(p), []string{})
	want(t, "a group with fewer releases than the belt keeps all of them", ruleFor(p, "@qits/angular@0.0.1"), KeptRelease)
}

func TestABuildThatIsNotAReleaseGetsNoBelt(t *testing.T) {
	f := (&fake{}).
		add("@qits/ui@1.0.0", "@qits/ui", true, daysAgo(400), "a").
		add("@qits/ui@1.1.0-main.gab854a1", "@qits/ui", false, daysAgo(120), "b")
	p := f.plan(window, None)
	want(t, "dead", dead(p), []string{"@qits/ui@1.1.0-main.gab854a1"})
	want(t, "rule", p.Dead[0].Rule, "superseded and unaccessed for longer than P90D")
}

func TestAPinKeepsAnIdentityTheBeltAndTheWindowBothCondemned(t *testing.T) {
	f := (&fake{}).
		add("qits-ci-daemon@2026.701.1", "qits-ci-daemon", false, daysAgo(365), "old").
		add("qits-ci-daemon@2026.801.1", "qits-ci-daemon", true, daysAgo(300), "new")
	pinned := func(c Candidate) string {
		if strings.HasSuffix(c.Identity, "2026.701.1") {
			return "pinned by qits-ci daemon ladder"
		}
		return ""
	}
	p := f.plan(window, pinned)
	want(t, "dead", dead(p), []string{})
	want(t, "rule", ruleFor(p, "qits-ci-daemon@2026.701.1"), "pinned by qits-ci daemon ladder")
	want(t, "retained", retained(p), []string{"new", "old"})
}

func TestWhichReleaseIsNewestIsTheAdaptersAnswer(t *testing.T) {
	f := (&fake{newestFirst: true}).
		add("app:newest", "app", true, daysAgo(380), "a").
		add("app:middle", "app", true, daysAgo(390), "b").
		add("app:oldest", "app", true, daysAgo(400), "c")
	want(t, "dead", dead(f.plan(window, None)), []string{"app:oldest"})
}

func TestAtAZeroWindowTheKeepClassesAreTheWholeRetentionPolicy(t *testing.T) {
	f := (&fake{}).
		add("@qits/ui@0.0.1", "@qits/ui", true, daysAgo(400), "v1").
		add("@qits/ui@0.0.2", "@qits/ui", true, daysAgo(380), "v2").
		add("@qits/ui@0.0.3", "@qits/ui", true, daysAgo(360), "v3").
		add("@qits/ui@1.0.0-main.gab854a1", "@qits/ui", false, now.Add(-time.Second), "warm").
		add("@qits/ui@1.0.0-main.gcafe123", "@qits/ui", false, daysAgo(400), "pinned")
	pinned := func(c Candidate) string {
		if strings.HasSuffix(c.Identity, "gcafe123") {
			return "pinned by something live"
		}
		return ""
	}
	p := f.plan(0, pinned)
	// The third release AND the build pulled a second ago: being warm is no keep.
	want(t, "dead", dead(p), []string{"@qits/ui@0.0.1", "@qits/ui@1.0.0-main.gab854a1"})
	want(t, "dead rule", ruleFor(p, "@qits/ui@1.0.0-main.gab854a1"), "superseded and unaccessed for longer than P0D")
	want(t, "belt rule", ruleFor(p, "@qits/ui@0.0.3"), KeptRelease)
	want(t, "pin rule", ruleFor(p, "@qits/ui@1.0.0-main.gcafe123"), "pinned by something live")
}

func TestTheRuleSentenceNamesTheBeltAndTheConfiguredWindow(t *testing.T) {
	for _, part := range []string{"P90D", "last 2 released versions", "use keeps it alive"} {
		if !strings.Contains(Rule(window), part) {
			t.Errorf("Rule(P90D) lacks %q", part)
		}
	}
	for _, part := range []string{"P0D", "keep-classes ARE the retention policy"} {
		if !strings.Contains(Rule(0), part) {
			t.Errorf("Rule(P0D) lacks %q", part)
		}
	}
	if strings.Contains(Rule(0), "use keeps it alive") {
		t.Error("Rule(P0D) must not say that use keeps anything alive")
	}
	want(t, "the frozen zero rule", Rule(0), "own: always keep the last 2 released versions of every identity group and everything a live pin names; delete the rest once unaccessed for longer than P0D. The window is zero, so the keep-classes ARE the retention policy: an identity nothing names is condemned on the run that finds it, and use keeps nothing alive on its own.")
}

// GcScopedPlanTest: a blob two repositories both give up is freed by a
// whole-store sweep, and by neither repository's own figure.
func TestABlobCondemnedInTwoRepositoriesStaysRetainedInEachScopedPlan(t *testing.T) {
	f := (&fake{}).
		addIn("quay", "quay/tool:1", "quay/tool", false, daysAgo(40), "shared", "quay-only").
		addIn("hub", "hub/tool:1", "hub/tool", false, daysAgo(40), "shared", "hub-only")
	p := f.plan(30*24*time.Hour, None)
	whole := p.Figures("", nil)
	want(t, "released", whole.Released, 3)
	want(t, "whole store", keys(whole.Sweepable), []string{"hub-only", "quay-only", "shared"})
	quay := p.Figures("quay", nil)
	want(t, "quay released", quay.Released, 2)
	want(t, "quay may free only its own", keys(quay.Sweepable), []string{"quay-only"})
	want(t, "hub may free only its own", keys(p.Figures("hub", nil).Sweepable), []string{"hub-only"})
}

func TestAScopedPlanKeepsTheOtherRepositorysBlobsLive(t *testing.T) {
	f := (&fake{}).
		addIn("npm", "@qits/a@1.0.0", "npm/@qits/a", false, daysAgo(40), "cold-a").
		addIn("npm", "@qits/a@2.0.0", "npm/@qits/a", false, daysAgo(1), "warm-a").
		addIn("other", "@other/b@1.0.0", "other/@other/b", false, daysAgo(40), "cold-b")
	p := f.plan(30*24*time.Hour, None)
	want(t, "npm", keys(p.Figures("npm", nil).Sweepable), []string{"cold-a"})
	want(t, "a repository that condemns nothing", keys(p.Figures("hub", nil).Sweepable), []string{})
	want(t, "whole", keys(p.Figures("", nil).Sweepable), []string{"cold-a", "cold-b"})
}

// The grace window in the figures (BlobSweep.heldWhole): a dead identity
// with a young stamp or one young blob is withheld whole.
func TestTheDryRunWithholdsAYoungIdentityWhole(t *testing.T) {
	grace := GraceAt(now, 6*time.Hour)
	young := now.Add(-time.Hour)
	old := daysAgo(30)
	p := Plan{Retained: map[string]struct{}{}, Dead: []Dead{
		{Identity: Identity{Repository: "r", Identity: "young-row", Rule: ""}, StampedAt: young, Blobs: []Blob{{Key: "a", ID: "a", Size: 1, StoredAt: old}}},
		{Identity: Identity{Repository: "r", Identity: "young-blob", Rule: ""}, StampedAt: old, Blobs: []Blob{{Key: "b", ID: "b", Size: 2, StoredAt: young}, {Key: "c", ID: "c", Size: 4, StoredAt: old}}},
		{Identity: Identity{Repository: "r", Identity: "old", Rule: ""}, StampedAt: old, Blobs: []Blob{{Key: "d", ID: "d", Size: 8, StoredAt: old}}},
		{Identity: Identity{Repository: "r", Identity: "no-stamp", Rule: ""}, Blobs: []Blob{{Key: "e", ID: "e", Size: 16}}},
	}}
	matured := p.Figures("", &grace)
	want(t, "sweepable", keys(matured.Sweepable), []string{"d", "e"})
	want(t, "withheld", keys(matured.Withheld), []string{"a", "b", "c"})
	want(t, "bytes", Bytes(matured.Withheld), int64(7))
	want(t, "no grace", keys(p.Figures("", nil).Sweepable), []string{"a", "b", "c", "d", "e"})
	if !grace.Holds(young, nil) || grace.Holds(old, nil) || grace.Holds(time.Time{}, nil) {
		t.Error("Holds: a young stamp holds; an old one and an unknown one do not")
	}
}

// A blob a kept identity also names is not freed.
func TestABlobAKeptIdentityStillNamesSurvives(t *testing.T) {
	f := (&fake{}).
		add("app:old", "app", false, daysAgo(400), "shared", "own").
		add("app:new", "app", false, daysAgo(1), "shared")
	p := f.plan(window, None)
	want(t, "dead", dead(p), []string{"app:old"})
	want(t, "sweepable", keys(p.Figures("", nil).Sweepable), []string{"own"})
	held := OwnPlan(f.less, f.candidates, window, now, None, map[string]struct{}{"own": {}})
	want(t, "held outside the candidates", keys(held.Figures("", nil).Sweepable), []string{})
}
