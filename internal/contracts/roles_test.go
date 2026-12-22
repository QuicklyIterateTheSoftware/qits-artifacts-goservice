package contracts_test

import (
	"net/http"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/contracts"
)

// TestRoles holds the callers docs/openapi.yml names to the whole service,
// gate and publish guard included. It has a front of its own.
func TestRoles(t *testing.T) {
	p := newFront(t)
	setUp := func(_ *testing.T, state string) map[string]any {
		// The front's services live as long as t, not the sub-test: the
		// service answers later probes too.
		params, err := p.setUp(state)
		if err != nil {
			t.Fatal(setupReason(err))
		}
		out := map[string]any{}
		for name, v := range params {
			out[name] = v
		}
		return out
	}
	// The first probes come before any recorded request.
	setUp(t, "a store with nothing published")
	contracts.CheckRoles(t, contracts.RolesOptions{
		Golden: contracts.GoldenOptions{BaseURL: p.url, Setup: setUp},
		Authorization: func(_ *testing.T, roles ...string) string {
			return "Bearer " + p.current.Load().token(strings.Join(roles, "+"))
		},
	})
}

// TestAPublishRefusesSystem: qits:system passes every role check of the
// service but the publish guard, which CheckRoles does not try.
func TestAPublishRefusesSystem(t *testing.T) {
	p := newFront(t)
	if _, err := p.setUp("a store with nothing published"); err != nil {
		t.Fatal(setupReason(err))
	}
	for method, paths := range map[string][]string{
		http.MethodPut: {"/artifacts/apk/a/1", "/artifacts/daemons/a/1", "/artifacts/docs/docs/a/-/1", "/artifacts/go/go/a/@v/v1.0.0.mod",
			"/artifacts/maven/maven/g/a/1/a-1.pom", "/artifacts/npm/npm/a", "/artifacts/sboms/npm/a/-/1", "/v2/qits/a/manifests/1"},
		http.MethodPost:  {"/v2/qits/a/blobs/uploads/"},
		http.MethodPatch: {"/v2/qits/a/blobs/uploads/x"},
	} {
		for _, path := range paths {
			req, err := http.NewRequestWithContext(t.Context(), method, p.url+path, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+p.current.Load().token(callerSystem))
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if res.StatusCode != http.StatusForbidden {
				t.Errorf("%s %s as qits:system: %d, want 403", method, path, res.StatusCode)
			}
		}
	}
}
