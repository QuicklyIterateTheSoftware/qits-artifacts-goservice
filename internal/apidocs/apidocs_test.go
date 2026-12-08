package apidocs_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// get reads path with a bearer, or with the live browser session when
// bearer is empty.
func get(t *testing.T, env *testkit.Env, path, bearer string, header ...string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest("GET", env.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	} else {
		req.Header.Set("Cookie", "qits-session="+testkit.LiveSession)
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	return env.Do(t, req)
}

func TestTheDocumentInEveryFormat(t *testing.T) {
	env := testkit.Start(t, testkit.Options{})
	agent := env.Idp.Agent(t)
	yaml := "application/yaml;charset=UTF-8"
	asJSON := "application/json;charset=UTF-8"
	for _, c := range []struct {
		path, accept, contentType string
	}{
		{"/artifacts/q/openapi", "", yaml},
		{"/artifacts/q/openapi?format=yaml", "", yaml},
		{"/artifacts/q/openapi?format=json", "", asJSON},
		{"/artifacts/q/openapi", "application/json", asJSON},
		{"/artifacts/q/openapi.json", "", asJSON},
		{"/artifacts/q/openapi.yaml", "application/json", yaml},
		{"/artifacts/q/openapi.yml", "", yaml},
	} {
		res, body := get(t, env, c.path, agent, "Accept", c.accept)
		if res.StatusCode != 200 || res.Header.Get("Content-Type") != c.contentType {
			t.Errorf("%s (Accept %q): %d %s", c.path, c.accept, res.StatusCode, res.Header.Get("Content-Type"))
			continue
		}
		if c.contentType == yaml {
			if !strings.Contains(body, "openapi: 3.1.0") || !strings.Contains(body, "title: qits-artifacts API") {
				t.Errorf("%s is not the committed document", c.path)
			}
			continue
		}
		var doc struct {
			Info  struct{ Title string }
			Paths map[string]any
		}
		if err := json.Unmarshal([]byte(body), &doc); err != nil || doc.Info.Title != "qits-artifacts API" || len(doc.Paths) == 0 {
			t.Errorf("%s is not the document as JSON: %v", c.path, err)
		}
	}
}

func TestSwaggerUI(t *testing.T) {
	env := testkit.Start(t, testkit.Options{})
	agent := env.Idp.Agent(t)

	res, _ := get(t, env, "/artifacts/q/swagger-ui", agent)
	if res.StatusCode != 302 || res.Header.Get("Location") != "/artifacts/q/swagger-ui/" {
		t.Errorf("the page without its slash: %d to %q", res.StatusCode, res.Header.Get("Location"))
	}
	for path, want := range map[string][2]string{
		"/artifacts/q/swagger-ui/":                     {"text/html", `<div id="swagger-ui">`},
		"/artifacts/q/swagger-ui/index.html":           {"text/html", `src="init.js"`},
		"/artifacts/q/swagger-ui/init.js":              {"javascript", `url: "../openapi"`},
		"/artifacts/q/swagger-ui/swagger-ui-bundle.js": {"javascript", "SwaggerUIBundle"},
		"/artifacts/q/swagger-ui/swagger-ui.css":       {"text/css", ".swagger-ui"},
	} {
		res, body := get(t, env, path, agent)
		if res.StatusCode != 200 || !strings.Contains(res.Header.Get("Content-Type"), want[0]) || !strings.Contains(body, want[1]) {
			t.Errorf("%s: %d %s, %d bytes", path, res.StatusCode, res.Header.Get("Content-Type"), len(body))
		}
	}
	for _, path := range []string{"/artifacts/q/swagger-ui/nothing.js", "/artifacts/q/swagger-ui/a/b", "/artifacts/q/swagger-ui/LICENSE/x"} {
		if res, _ := get(t, env, path, agent); res.StatusCode != 404 {
			t.Errorf("%s: %d, want 404", path, res.StatusCode)
		}
	}
}

// The landing app frames the page with the person's browser session and no
// bearer; the page then reads the document the same way.
func TestTheBrowserSessionOpensThePageAndTheDocument(t *testing.T) {
	env := testkit.Start(t, testkit.Options{})
	for _, path := range []string{"/artifacts/q/swagger-ui/", "/artifacts/q/swagger-ui/swagger-ui.css", "/artifacts/q/openapi"} {
		if res, _ := get(t, env, path, ""); res.StatusCode != 200 {
			t.Errorf("%s with a live session: %d", path, res.StatusCode)
		}
	}
	if res, _ := get(t, env, "/artifacts/q/swagger-ui", ""); res.StatusCode != 302 {
		t.Errorf("the redirect with a live session: %d", res.StatusCode)
	}
	// No credential at all: the gate's 401.
	req, _ := http.NewRequest("GET", env.URL+"/artifacts/q/swagger-ui/", nil)
	if res, _ := env.Do(t, req); res.StatusCode != 401 {
		t.Errorf("the page with no credential: %d", res.StatusCode)
	}
}
