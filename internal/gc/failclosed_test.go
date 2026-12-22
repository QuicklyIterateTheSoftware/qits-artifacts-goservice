package gc

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/settings"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

// FAIL CLOSED, ONE PIN SOURCE AT A TIME, on a store with dead identities.
// Each of the five sources fails alone, once as a supplied member that is
// missing and once as an HTTP reader whose service answers 503. Every time:
// the sweep answers 200 with "aborted" and deletes nothing, and the plan
// says executable:false. With all five answering, the same store is swept.
// The retired qits-ci daemon is no source (qits-3878); qits-system's runner
// image pins are (qits-4786).
func TestEachPinSourceAloneFailsTheWholeRun(t *testing.T) {
	// The five pin services, as one stub: <base>/<service>/api/...
	documents := map[string]string{
		"/deployments/api/pins": `{"pins":[{"applicationName":"app","shas":["2026.1.1"]}]}`,
		"/maintenance/api/pins": `{"generatedAt":"2026-09-04T20:00:00Z","repositories":[],"pins":[{"ecosystem":"daemon","name":"ci-daemon","version":"2026.1.1"},{"ecosystem":"maven","name":"eu.wohlben.qits:lib","version":"2026.1.1"},` +
			`{"ecosystem":"npm","name":"pkg","version":"2026.1.1"},{"ecosystem":"go","name":"` + goLib + `","version":"v0.1.0"}]}`,
		"/workspaces/api/pins": `{"generatedAt":"2026-09-05T06:00:00Z","pins":[]}`,
		"/projects/api/pins":   `{"generatedAt":"2026-09-05T06:00:00Z","pins":[]}`,
		"/system/api/pins":     `{"generatedAt":"2026-12-22T22:00:00Z","pins":[]}`,
	}
	var down atomic.Value // the path that answers 503
	down.Store("")
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := documents[r.URL.Path]
		if !ok || down.Load() == r.URL.Path {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	defer stub.Close()
	env := realStore(t, testkit.Options{}, func(s *settings.Settings) {
		s.Deployments.BaseURL = stub.URL + "/deployments/api"
		s.Maintenance.BaseURL = stub.URL + "/maintenance/api"
		s.Workspaces.BaseURL = stub.URL + "/workspaces/api"
		s.Projects.BaseURL = stub.URL + "/projects/api"
		s.System.BaseURL = stub.URL + "/system/api"
	})
	p := publisherOf(t, env)
	for n := 1; n <= 5; n++ {
		must(t, p.generation(n))
	}
	ageEverything(t, env, 30*24*time.Hour)
	all := "2026.1.1 2026.1.2 2026.1.3 2026.1.4 2026.1.5"
	untouched := map[string]string{"daemons": all, "docs": all, "maven": all, "npm": all, "oci": all, "sboms": all, "go": "v0.1.0 v0.2.0 v0.3.0 v0.4.0 v0.5.0"}
	before := strings.Join(volumeFiles(t, env), "\n")
	system := env.Idp.System(t)

	refused := func(name, body, wantInReason string) {
		t.Helper()
		sweep := decode[sweepReport](t, post(t, env, "/artifacts/api/gc/sweep", system, body))
		// A pin source that does not answer is never repaired: the run aborts.
		if sweep.Aborted == nil || !strings.Contains(*sweep.Aborted, wantInReason) || sweep.Disk != nil || sweep.Sweep.BlobsUnlinked != 0 || len(sweep.Warnings) != 0 {
			t.Errorf("%s: sweep %+v, want aborted with %q", name, str(sweep.Aborted), wantInReason)
		}
		for _, line := range sweep.Types {
			if len(line.Deleted) != 0 || line.Error == nil {
				t.Errorf("%s: type %s: %+v", name, line.Type, line)
			}
		}
		plan := decode[planReport](t, post(t, env, "/artifacts/api/gc/plan", system, body))
		if plan.Executable || len(plan.PinFailures) != 1 || !strings.Contains(plan.PinFailures[0], wantInReason) {
			t.Errorf("%s: plan executable %v, failures %v", name, plan.Executable, plan.PinFailures)
		}
		wantStanding(t, env, untouched)
		if strings.Join(volumeFiles(t, env), "\n") != before {
			t.Errorf("%s: the volume changed", name)
		}
	}

	members := []struct{ member, service, path string }{
		{"deployments", "qits-platform-deployments", "/deployments/api/pins"},
		{"dependencies", "qits-platform-maintenance", "/maintenance/api/pins"},
		{"workspaceLaunches", "qits-workspaces", "/workspaces/api/pins"},
		{"projectLaunches", "qits-projects", "/projects/api/pins"},
		{"runnerImages", "qits-system", "/system/api/pins"},
	}
	for _, m := range members {
		// Supplied, with this one member null.
		body := strings.Replace(e2ePins, `"`+m.member+`":`, `"`+m.member+`":null,"was":`, 1)
		refused("supplied without "+m.member, body, "supplied: "+m.service)
		refused("supplied without "+m.member, body, "no '"+m.member+"' document was supplied, so this source is unanswered")
		// Read over HTTP, with this one service down.
		down.Store(m.path)
		refused(m.service+" down", "", m.service)
		refused(m.service+" down", "", stub.URL+m.path)
		down.Store("")
	}

	// All five answer: the run reads its pins over HTTP and deletes the dead.
	sweep := decode[sweepReport](t, post(t, env, "/artifacts/api/gc/sweep", system, ""))
	if sweep.Aborted != nil {
		t.Fatalf("with every source answering: %s", *sweep.Aborted)
	}
	for i, source := range sweep.Pins {
		if !source.Answered || source.URL != stub.URL+members[i].path || source.Source != members[i].service {
			t.Errorf("source %d: %+v", i, source)
		}
	}
	left := "2026.1.1 2026.1.4 2026.1.5"
	wantStanding(t, env, map[string]string{"daemons": left, "docs": "2026.1.4 2026.1.5", "maven": left, "npm": left, "oci": left, "sboms": left, "go": "v0.1.0 v0.4.0 v0.5.0"})
	rowsAndFilesAgree(t, env)
}
