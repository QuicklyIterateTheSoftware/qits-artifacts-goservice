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
// Each source fails alone as a supplied member that is missing, and each of
// the four HTTP readers with its service answering 503. Every time: the sweep
// answers 200 with "aborted" and deletes nothing, and the plan says
// executable:false. A run without supplied pins never deletes, also with all
// four answering: nobody named the images in use (qits-6007). With every
// source supplied, the same store is swept.
func TestEachPinSourceAloneFailsTheWholeRun(t *testing.T) {
	// The four pin services, as one stub: <base>/<service>/api/...
	documents := map[string]string{
		"/deployments/api/pins": `{"pins":[{"applicationName":"app","shas":["2026.1.1"]}]}`,
		"/maintenance/api/pins": `{"generatedAt":"2026-09-04T20:00:00Z","repositories":[],"pins":[{"ecosystem":"daemon","name":"ci-daemon","version":"2026.1.1"},{"ecosystem":"maven","name":"eu.wohlben.qits:lib","version":"2026.1.1"},` +
			`{"ecosystem":"npm","name":"pkg","version":"2026.1.1"},{"ecosystem":"go","name":"` + goLib + `","version":"v0.1.0"}]}`,
		"/workspaces/api/pins": `{"generatedAt":"2026-09-05T06:00:00Z","pins":[]}`,
		"/projects/api/pins":   `{"generatedAt":"2026-09-05T06:00:00Z","pins":[]}`,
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

	refused := func(name, body, wantInReason string, failures int) {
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
		if plan.Executable || len(plan.PinFailures) != failures || !strings.Contains(plan.PinFailures[0], wantInReason) {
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
		{"runnerImages", "qits-system", ""},
	}
	for _, m := range members {
		// Supplied, with this one member null.
		body := strings.Replace(e2ePins, `"`+m.member+`":`, `"`+m.member+`":null,"was":`, 1)
		refused("supplied without "+m.member, body, "supplied: "+m.service, 1)
		refused("supplied without "+m.member, body, "no '"+m.member+"' document was supplied, so this source is unanswered", 1)
		if m.path == "" {
			continue
		}
		// Read over HTTP, with this one service down.
		down.Store(m.path)
		refused(m.service+" down", "", m.service, 2)
		refused(m.service+" down", "", stub.URL+m.path, 2)
		down.Store("")
	}

	// All four answer. Nobody named the images in use, so nothing goes: neither
	// without a body nor with one that brings no pins.
	for name, body := range map[string]string{"no body": "", "null": "null", "no pins": "{}", "null pins": `{"pins":null}`} {
		refused(name, body, "nodes-control node images: IllegalStateException: only a request names the images in use on the nodes", 1)
	}
	sweep := decode[sweepReport](t, post(t, env, "/artifacts/api/gc/sweep", system, ""))
	for i, source := range sweep.Pins[:4] {
		if !source.Answered || source.URL != stub.URL+members[i].path || source.Source != members[i].service {
			t.Errorf("source %d: %+v", i, source)
		}
	}

	// The same answers, sent with the images of the nodes: the dead go.
	sweep = decode[sweepReport](t, post(t, env, "/artifacts/api/gc/sweep", system, `{"pins":{"deployments":`+documents["/deployments/api/pins"]+
		`,"dependencies":`+documents["/maintenance/api/pins"]+`,"workspaceLaunches":`+documents["/workspaces/api/pins"]+
		`,"projectLaunches":`+documents["/projects/api/pins"]+`,"nodeImages":{"pins":[{"image":"qits/other","version":"1"}],"digests":[]}}}`))
	if sweep.Aborted != nil {
		t.Fatalf("with every source supplied: %s", *sweep.Aborted)
	}
	left := "2026.1.1 2026.1.4 2026.1.5"
	wantStanding(t, env, map[string]string{"daemons": left, "docs": "2026.1.4 2026.1.5", "maven": left, "npm": left, "oci": left, "sboms": left, "go": "v0.1.0 v0.4.0 v0.5.0"})
	rowsAndFilesAgree(t, env)
}
