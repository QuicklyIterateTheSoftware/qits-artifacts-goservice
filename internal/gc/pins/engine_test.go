package pins_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/pins"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/settings"
)

// CiDaemonPinsTest.aPinnedIdentityIsKeptByTheEngineUnderThePinsOwnName: a
// daemon version that qits-ci pins, read over HTTP, is kept by the one rule
// with the pin's sentence, however long ago it was read.
func TestAPinnedIdentityIsKeptByTheEngineUnderThePinsOwnName(t *testing.T) {
	answers := map[string]string{
		"/deployments/pins": `{"pins":[{"applicationName":"qits-answering","shas":["2026.1.1"]}]}`,
		"/ci/daemon":        `{"daemonName":"qits-ci-daemon","daemonVersion":"2026.805.1","previousDaemonVersion":"","source":"adopted"}`,
		"/maintenance/pins": `{"pins":[{"ecosystem":"maven","name":"eu.wohlben.qits:qits-answering","version":"2026.1.1"}]}`,
		"/workspaces/pins":  `{"pins":[]}`,
		"/projects/pins":    `{"pins":[]}`,
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(answers[r.URL.Path]))
	}))
	defer server.Close()
	s := settings.Defaults("example.org")
	at := func(name string) settings.PinSource {
		return settings.PinSource{BaseURL: server.URL + "/" + name, Timeout: 5 * time.Second}
	}
	s.Deployments, s.CI, s.Maintenance, s.Workspaces, s.Projects = at("deployments"), at("ci"), at("maintenance"), at("workspaces"), at("projects")
	p := pins.NewReader(&app.Deps{}, s).Read(context.Background(), nil)
	if !p.Complete() {
		t.Fatal(p.WhyIncomplete())
	}

	now := time.Now()
	candidate := engine.Candidate{
		Repository: "daemons", Identity: "qits-ci-daemon@2026.805.1", Group: "qits-ci-daemon",
		LastAccessAt: now.Add(-365 * 24 * time.Hour),
		Blobs:        []engine.Blob{engine.FileBlob("daemons/qits-ci-daemon/2026.805.1", "binary", 1, time.Time{})},
	}
	pinned := func(c engine.Candidate) string {
		return p.PinsDaemonVersion(c.Group, c.Identity[strings.LastIndex(c.Identity, "@")+1:])
	}
	less := func(a, b engine.Candidate) bool { return a.Identity < b.Identity }
	plan := engine.OwnPlan(less, []engine.Candidate{candidate}, 90*24*time.Hour, now, pinned, nil)
	if len(plan.Dead) != 0 {
		t.Fatalf("dead: %+v", plan.Dead)
	}
	if len(plan.Kept) != 1 || plan.Kept[0].Rule != pins.ByCI {
		t.Fatalf("kept: %+v, want one identity kept by %q", plan.Kept, pins.ByCI)
	}
	if _, retained := plan.Retained[candidate.Blobs[0].Key]; !retained {
		t.Errorf("the pinned identity's blob is not retained: %v", plan.Retained)
	}
}
