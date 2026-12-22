package docs_test

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

const (
	revalidate = "public, max-age=0, must-revalidate"
	immutable  = "public, max-age=31536000, immutable"
)

// The three spellings of a version, and what each site name may be: the route
// matrix of qits-docs (DocsPathsTest).
func TestPageRoutes(t *testing.T) {
	env := start(t, nil)
	agent := env.Idp.Agent(t)
	bundle := site(t, map[string]string{"index.html": "entry", "assets/app.js": "js", "sub/index.html": "sub", "a b.txt": "space"})
	for _, name := range []string{"@qits/ui-components", "ui-components", "someproject/somelib", "a/b/c/d", "quarkus-things", "apiary", "@qits/api", "read/@qits/ui", "api/sites", "q/health"} {
		publish(t, env, name, "2026.807.0", bundle, nil)
	}
	const file404 = "no such file in "
	for _, c := range []struct {
		path        string
		status      int
		body        string // of a file, or the error
		cache       string
		contentType string
	}{
		{"/docs/@qits/ui-components/-/2026.807.0/", 200, "entry", revalidate, "text/html; charset=utf-8"},
		{"/docs/@qits/ui-components/-/2026.807.0/index.html", 200, "entry", revalidate, "text/html; charset=utf-8"},
		{"/docs/@qits/ui-components/-/2026.807.0/sub/index.html", 200, "sub", revalidate, "text/html; charset=utf-8"},
		{"/docs/@qits/ui-components/-/2026.807.0/assets/app.js", 200, "js", immutable, "text/javascript; charset=utf-8"},
		{"/docs/@qits/ui-components/-/2026.807.0/a%20b.txt", 200, "space", immutable, textPlain},
		{"/docs/%40qits/ui-components/-/2026.807.0/", 200, "entry", revalidate, "text/html; charset=utf-8"},
		{"/docs/@qits%2Fui-components/-/2026.807.0/", 200, "entry", revalidate, "text/html; charset=utf-8"},
		{"/docs/ui-components/-/2026.807.0/", 200, "entry", revalidate, "text/html; charset=utf-8"},
		{"/docs/someproject/somelib/-/2026.807.0/", 200, "entry", revalidate, "text/html; charset=utf-8"},
		{"/docs/a/b/c/d/-/2026.807.0/", 200, "entry", revalidate, "text/html; charset=utf-8"},
		// Reserved are the two prefixes only, and only at the start.
		{"/docs/quarkus-things/-/2026.807.0/", 200, "entry", revalidate, "text/html; charset=utf-8"},
		{"/docs/apiary/-/2026.807.0/", 200, "entry", revalidate, "text/html; charset=utf-8"},
		{"/docs/@qits/api/-/2026.807.0/", 200, "entry", revalidate, "text/html; charset=utf-8"},
		{"/docs/read/@qits/ui/-/2026.807.0/", 200, "entry", revalidate, "text/html; charset=utf-8"},
		{"/docs/api/sites/-/2026.807.0", 404, "not a docs page: /docs/api/sites/-/2026.807.0", "no-store", textPlain},
		{"/docs/api/sites/-/2026.807.0/", 404, "not a docs page: /docs/api/sites/-/2026.807.0/", "no-store", textPlain},
		{"/docs/api%2Fsites/-/2026.807.0/", 404, "not a docs page: /docs/api%2Fsites/-/2026.807.0/", "no-store", textPlain},
		{"/docs/q/health/-/2026.807.0/index.html", 404, "not a docs page: /docs/q/health/-/2026.807.0/index.html", "no-store", textPlain},
		// A site without a version is no page, with or without the slash.
		{"/docs", 404, "not a docs page: /docs", "no-store", textPlain},
		{"/docs/", 404, "not a docs page: /docs/", "no-store", textPlain},
		{"/docs/@qits/ui-components", 404, "not a docs page: /docs/@qits/ui-components", "no-store", textPlain},
		{"/docs/@qits/ui-components/", 404, "not a docs page: /docs/@qits/ui-components/", "no-store", textPlain},
		{"/docs/a/b/c/d/e/-/1", 404, "not a docs page: /docs/a/b/c/d/e/-/1", "no-store", textPlain},
		{"/docs/api/nope", 404, "not a docs page: /docs/api/nope", "no-store", textPlain},
		// Not published: the same sentence for a site, a version and a path.
		{"/docs/nope/-/1/", 404, file404 + "nope@1: index.html", "no-store", textPlain},
		{"/docs/ui-components/-/1/", 404, file404 + "ui-components@1: index.html", "no-store", textPlain},
		{"/docs/ui-components/-/2026.807.0/sub/", 404, file404 + "ui-components@2026.807.0: sub/", "no-store", textPlain},
		{"/docs/ui-components/-/2026.807.0/<b>", 404, file404 + "ui-components@2026.807.0: <b>", "no-store", textPlain},
	} {
		res, body := send(t, env, "GET", c.path, agent, nil, nil)
		h := res.Header
		if res.StatusCode != c.status || body != c.body || h.Get("Cache-Control") != c.cache || h.Get("Content-Type") != c.contentType {
			t.Errorf("GET %s: %d %q (%s, %s), want %d %q (%s, %s)", c.path, res.StatusCode, body, h.Get("Content-Type"), h.Get("Cache-Control"), c.status, c.body, c.contentType, c.cache)
		}
	}

	// The version without a slash: to the directory, before any look at the
	// store, without the query.
	for path, want := range map[string]string{
		"/docs/@qits/ui-components/-/2026.807.0": "/docs/@qits/ui-components/-/2026.807.0/",
		"/docs/nope/-/1?x=1":                     "/docs/nope/-/1/",
	} {
		res, body := noRedirect(t, env, path, http.Header{"Authorization": {"Bearer " + agent}})
		if res.StatusCode != 302 || body != "" || res.Header.Get("Location") != want || res.Header.Get("Cache-Control") != "no-store" {
			t.Errorf("GET %s: %d %q %v, want a 302 to %s", path, res.StatusCode, body, res.Header, want)
		}
	}

	// The file is the store's: the same ETag and length, on GET and HEAD.
	stored, _ := send(t, env, "HEAD", "/artifacts/docs/docs/ui-components/-/2026.807.0/index.html", agent, nil, nil)
	for _, method := range []string{"GET", "HEAD"} {
		res, _ := send(t, env, method, "/docs/ui-components/-/2026.807.0/", agent, nil, nil)
		if res.StatusCode != 200 || res.Header.Get("ETag") == "" || res.Header.Get("ETag") != stored.Header.Get("ETag") || res.Header.Get("Content-Length") != "5" {
			t.Errorf("%s of the entry: %d %v", method, res.StatusCode, res.Header)
		}
	}
	// On the store's own route the entry stays as it was.
	if stored.Header.Get("Cache-Control") != immutable {
		t.Errorf("the store's route: %v", stored.Header)
	}

	// Nothing is written here, by a CI run neither.
	for _, method := range []string{"PUT", "POST", "DELETE", "PATCH"} {
		res, body := send(t, env, method, "/docs/ui-components/-/3.0/", env.Idp.CIRun(t), bundle, nil)
		if res.StatusCode != 405 || body != "the docs pages are read only" || res.Header.Get("Allow") != "GET, HEAD" {
			t.Errorf("%s: %d %q", method, res.StatusCode, body)
		}
	}
}

// noRedirect is a GET that shows a redirect instead of following it.
func noRedirect(t testing.TB, env *testkit.Env, path string, header http.Header) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest("GET", env.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header = header
	res, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var body strings.Builder
	if _, err := io.Copy(&body, res.Body); err != nil {
		t.Fatal(err)
	}
	return res, body.String()
}

// The callers of the pages (IngressCallersTest of qits-docs): a frame and its
// files send the session cookie alone; a machine sends a token of any role.
func TestPageCallers(t *testing.T) {
	env := start(t, nil)
	publish(t, env, "@qits/ui", "1.0", site(t, map[string]string{"index.html": "entry", "app.js": "js"}), nil)
	const dir = "/docs/@qits/ui/-/1.0"
	cookie := "qits-session=" + testkit.LiveSession
	frame := func(cookie string) http.Header {
		h := http.Header{"Sec-Fetch-Mode": {"navigate"}, "Sec-Fetch-Dest": {"iframe"}, "Accept": {"text/html"}}
		if cookie != "" {
			h.Set("Cookie", cookie)
		}
		return h
	}
	script := func(cookie string) http.Header {
		h := http.Header{"Sec-Fetch-Mode": {"no-cors"}, "Sec-Fetch-Dest": {"script"}}
		if cookie != "" {
			h.Set("Cookie", cookie)
		}
		return h
	}
	for _, c := range []struct {
		name, path string
		header     http.Header
		status     int
		location   string // a part of it
	}{
		{"a frame with a session", dir + "/index.html", frame(cookie), 200, ""},
		{"a frame on the directory", dir + "/", frame(cookie), 200, ""},
		{"a frame without the slash", dir, frame(cookie), 302, dir + "/"},
		{"a script of the frame", dir + "/app.js", script(cookie), 200, ""},
		{"the catalog with a session", "/docs/api/sites", script(cookie), 200, ""},
		{"a frame without a session", dir + "/", frame(""), 302, "/idp/login"},
		{"a frame with a dead session", dir + "/", frame("qits-session=gone"), 302, "/idp/login"},
		{"a script without a session", dir + "/app.js", script(""), 401, ""},
		{"a machine without a credential", dir + "/app.js", http.Header{}, 401, ""},
		{"an agent", dir + "/", http.Header{"Authorization": {"Bearer " + env.Idp.Agent(t)}}, 200, ""},
		{"a service", dir + "/", http.Header{"Authorization": {"Bearer " + env.Idp.System(t)}}, 200, ""},
		{"a CI run", dir + "/", http.Header{"Authorization": {"Bearer " + env.Idp.CIRun(t)}}, 200, ""},
	} {
		res, body := noRedirect(t, env, c.path, c.header)
		if res.StatusCode != c.status || !strings.Contains(res.Header.Get("Location"), c.location) {
			t.Errorf("%s: %d %q %v, want %d", c.name, res.StatusCode, body, res.Header, c.status)
		}
	}
}

// The three catalog reads.
func TestPageCatalog(t *testing.T) {
	env := start(t, nil)
	agent := env.Idp.Agent(t)
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	env.Deps.Now = func() time.Time { return now }
	get := func(path string) (int, string) {
		t.Helper()
		res, body := send(t, env, "GET", path, agent, nil, nil)
		want := "application/json; charset=utf-8"
		if res.StatusCode != 200 {
			want = textPlain
		}
		if res.Header.Get("Content-Type") != want || res.Header.Get("Cache-Control") != "no-store" {
			t.Errorf("GET %s: the headers %v", path, res.Header)
		}
		return res.StatusCode, body
	}
	if status, body := get("/docs/api/sites"); status != 200 || body != `{"scopes":[]}` {
		t.Errorf("an empty catalog: %d %s", status, body)
	}
	one := site(t, map[string]string{"index.html": "hi", "a.js": "1"})
	publish(t, env, "@qits/ui", "1.0", one, map[string]string{"git.branch.name": "main"})
	now = now.Add(time.Hour)
	publish(t, env, "@qits/ui", "2.0", one, map[string]string{"git.branch.name": "feature/x"})
	publish(t, env, "@qits/angular/deep", "1.0", one, nil)
	publish(t, env, "@userflows/a", "1.0", one, nil)
	publish(t, env, "plain/nested", "1.0", one, nil)

	v1 := `{"version":"1.0","fileCount":2,"totalBytes":3,"publishedAt":"2026-12-08T10:00:00Z","metadata":{"git.branch.name":"main"}}`
	v2 := `{"version":"2.0","fileCount":2,"totalBytes":3,"publishedAt":"2026-12-08T11:00:00Z","metadata":{"git.branch.name":"feature/x"}}`
	for _, c := range []struct {
		path   string
		status int
		body   string
	}{
		{"/docs/api/sites", 200, `{"scopes":[{"scope":"@qits","docs":[` +
			`{"name":"@qits/angular/deep","shortName":"angular/deep","versionCount":1,"latestVersion":"1.0"},` +
			`{"name":"@qits/ui","shortName":"ui","versionCount":2,"latestVersion":"2.0"}]},` +
			`{"scope":"@userflows","docs":[{"name":"@userflows/a","shortName":"a","versionCount":1,"latestVersion":"1.0"}]},` +
			`{"scope":"","docs":[{"name":"plain/nested","shortName":"plain/nested","versionCount":1,"latestVersion":"1.0"}]}]}`},
		{"/docs/api/versions?site=@qits/ui", 200, `{"name":"@qits/ui","versions":[` + v2 + "," + v1 + `]}`},
		{"/docs/api/versions?site=@qits/ui&branch=+", 200, `{"name":"@qits/ui","versions":[` + v2 + "," + v1 + `]}`},
		{"/docs/api/versions?site=@qits/ui&branch=main", 200, `{"name":"@qits/ui","versions":[` + v1 + `]}`},
		{"/docs/api/versions?site=@qits/ui&branch=none", 200, `{"name":"@qits/ui","versions":[]}`},
		{"/docs/api/versions?site=plain/nested", 200, `{"name":"plain/nested","versions":[{"version":"1.0","fileCount":2,"totalBytes":3,"publishedAt":"2026-12-08T11:00:00Z"}]}`},
		{"/docs/api/versions", 400, "?site= is required"},
		{"/docs/api/versions?site=%20", 400, "?site= is required"},
		{"/docs/api/versions?site=nope", 404, "nothing is published under 'nope'"},
		{"/docs/api/versions?site=../x", 404, "nothing is published under '../x'"},
		{"/docs/api/versions?site=a%00", 404, "nothing is published under 'a\x00'"},
		{"/docs/api/version?site=plain/nested&version=1.0", 200, `{"name":"plain/nested","version":"1.0","fileCount":2,"totalBytes":3,"publishedAt":"2026-12-08T11:00:00Z","files":["a.js","index.html"]}`},
		{"/docs/api/version?site=plain/nested", 400, "?site= and ?version= are both required"},
		{"/docs/api/version?version=1.0", 400, "?site= and ?version= are both required"},
		{"/docs/api/version?site=plain/nested&version=9", 404, "no such version: plain/nested@9"},
		{"/docs/api/version?site=plain/nested&version=%00", 404, "no such version: plain/nested@\x00"},
	} {
		if status, body := get(c.path); status != c.status || body != c.body {
			t.Errorf("GET %s: %d %s, want %d %s", c.path, status, body, c.status, c.body)
		}
	}
	// The version document is the store's, byte for byte.
	_, stored := send(t, env, "GET", "/artifacts/docs/docs/@qits/ui/-/1.0", agent, nil, nil)
	if _, body := get("/docs/api/version?site=@qits/ui&version=1.0"); body != stored {
		t.Errorf("the version document: %s, the store's: %s", body, stored)
	}
}

// What is missing on the volume is a 404; a store that cannot answer is not.
func TestPageStoreFailures(t *testing.T) {
	env := start(t, nil)
	agent := env.Idp.Agent(t)
	publish(t, env, "site", "1.0", site(t, map[string]string{"index.html": "hi"}), nil)
	if err := os.Remove(filepath.Join(env.Data, "docs", "docs", "site", "-", "1.0", "index.html")); err != nil {
		t.Fatal(err)
	}
	if res, body := send(t, env, "GET", "/docs/site/-/1.0/", agent, nil, nil); res.StatusCode != 404 || body != "no such file in site@1.0: index.html" {
		t.Errorf("a file that is gone: %d %q", res.StatusCode, body)
	}
	for _, step := range []struct {
		sql   string
		paths map[string]string // path to the answer's body
	}{
		{"ALTER TABLE docs_file RENAME TO docs_file_away", map[string]string{
			"/docs/site/-/1.0/":                          "internal docs error",
			"/docs/api/version?site=site&version=1.0":    "internal docs error",
			"/artifacts/docs/docs/site/-/1.0":            "internal docs repository error",
			"/artifacts/docs/docs/site/-/1.0/index.html": "internal docs repository error",
		}},
		{"ALTER TABLE docs_site RENAME TO docs_site_away", map[string]string{
			"/docs/site/-/1.0/":                       "internal docs error",
			"/docs/api/sites":                         "internal docs error",
			"/docs/api/versions?site=site":            "internal docs error",
			"/docs/api/version?site=site&version=1.0": "internal docs error",
		}},
	} {
		if _, err := env.Pool.Exec(context.Background(), step.sql); err != nil {
			t.Fatal(err)
		}
		for path, want := range step.paths {
			res, body := send(t, env, "GET", path, agent, nil, nil)
			if res.StatusCode != 500 || body != want || res.Header.Get("Content-Type") != textPlain {
				t.Errorf("after %q, GET %s: %d %q", step.sql, path, res.StatusCode, body)
			}
		}
	}
}
