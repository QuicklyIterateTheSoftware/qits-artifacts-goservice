package apk

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/ingress"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

// withCookie asks with the browser session cookie and nothing else.
func withCookie(t *testing.T, env *testkit.Env, method, path, cookie string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, env.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Cookie", "qits-session="+cookie)
	return env.Do(t, req)
}

// The newest version on the inside: any signed-in person, by bearer or by
// session, reads it; nobody else does, and nothing beside it opens wider.
func TestLatestForASignedInPerson(t *testing.T) {
	c := &clock{at: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)}
	env := start(t, nil, c.now)
	ci := env.Idp.CIRun(t)
	app := "qits-landing-kotlinapp"
	for i, v := range []struct{ version, code, body string }{
		{"9.0", "90", "the oldest"}, {"2026.1218.1", "100", "the newest apk"},
	} {
		c.set(time.Date(2026, 12, 1+i, 9, 0, 0, 0, time.UTC))
		if res, out := put(t, env, "/"+app+"/"+v.version, ci, []byte(v.body), v.code, certPairs, false); res.StatusCode != 201 {
			t.Fatalf("publish %s: %d %s", v.version, res.StatusCode, out)
		}
	}
	person := env.Idp.Mint(t, []string{RoleUser}, map[string]any{"sub": "person-1"})
	digest := sha("the newest apk")
	wantJSON := `{"name":"qits-landing-kotlinapp","version":"2026.1218.1","versionCode":100,"sha256":"` + digest +
		`","sizeBytes":14,"certificateSha256":"` + certStored +
		`","url":"https://registry.qits.` + testkit.Domain + `/artifacts/apk/qits-landing-kotlinapp/latest"` +
		`,"segmentSize":10485760,"segments":[{"index":0,"offset":0,"length":14,"sha256":"` + digest + `"}]}`
	fileHeaders := map[string]string{
		"Accept-Ranges": "bytes",
		"Content-Type":  ContentType, "Content-Length": "14", "ETag": `"` + digest + `"`,
		"Content-Disposition": `attachment; filename="qits-landing-kotlinapp-2026.1218.1.apk"`,
		HeaderVersionCode:     "100", HeaderCertificate: certStored, "Cache-Control": "private, no-cache",
	}
	checkFile := func(who, method string, res *http.Response, out string) {
		t.Helper()
		want := "the newest apk"
		if method == "HEAD" {
			want = ""
		}
		if res.StatusCode != 200 || out != want {
			t.Errorf("%s, %s latest: %d %q", who, method, res.StatusCode, out)
		}
		for name, want := range fileHeaders {
			if got := res.Header.Get(name); got != want {
				t.Errorf("%s, %s latest, header %s: %q, want %q", who, method, name, got, want)
			}
		}
	}
	checkJSON := func(who, method string, res *http.Response, out string) {
		t.Helper()
		want := wantJSON
		if method == "HEAD" {
			want = ""
		}
		if res.StatusCode != 200 || out != want || res.Header.Get("Content-Type") != "application/json; charset=utf-8" ||
			res.Header.Get("Cache-Control") != "private, no-cache" {
			t.Errorf("%s, %s latest.json: %d %s %v\nwant: %s", who, method, res.StatusCode, out, res.Header, want)
		}
	}

	// A person's bearer, and every read role.
	for who, bearer := range map[string]string{
		"a person": person, "an admin": env.Idp.Admin(t), "an agent": env.Idp.Agent(t),
		"a service": env.Idp.System(t), "a CI run": ci,
	} {
		for _, method := range []string{"GET", "HEAD"} {
			res, out := get(t, env, method, "/"+app+"/latest", bearer)
			checkFile(who, method, res, out)
			res, out = get(t, env, method, "/"+app+"/latest.json", bearer)
			checkJSON(who, method, res, out)
		}
	}
	// A live session, with no other credential: the landing app's link.
	for _, method := range []string{"GET", "HEAD"} {
		res, out := withCookie(t, env, method, Mount+"/"+app+"/latest", testkit.LiveSession)
		checkFile("a session", method, res, out)
		res, out = withCookie(t, env, method, Mount+"/"+app+"/latest.json", testkit.LiveSession)
		checkJSON("a session", method, res, out)
	}

	// Refused: no credential (401), a token that is not valid (401), a valid
	// token without a role that reads here (403), a dead session (401).
	for _, path := range []string{"/" + app + "/latest", "/" + app + "/latest.json"} {
		for _, method := range []string{"GET", "HEAD"} {
			for who, c := range map[string]struct {
				bearer string
				status int
			}{
				"no credential":     {"", 401},
				"an invalid token":  {"not-a-token", 401},
				"no role":           {env.Idp.Mint(t, nil, nil), 403},
				"a stranger's role": {env.Idp.Mint(t, []string{"qits:contracts-stranger"}, nil), 403},
				"a desk":            {env.Idp.Mint(t, []string{"qits:desk", "qits:desk-admin"}, nil), 403},
				"an admin agent":    {env.Idp.Mint(t, []string{"qits:admin-agent"}, nil), 403},
				"a git reader":      {env.Idp.Mint(t, []string{"qits:git:read"}, nil), 403},
			} {
				if res, _ := get(t, env, method, path, c.bearer); res.StatusCode != c.status {
					t.Errorf("%s, %s %s: %d, want %d", who, method, path, res.StatusCode, c.status)
				}
			}
			if res, _ := withCookie(t, env, method, Mount+path, "gone"); res.StatusCode != 401 {
				t.Errorf("a dead session, %s %s: %d", method, path, res.StatusCode)
			}
		}
	}

	// The session opens exactly these two paths: not the version path, not
	// the explorer API, not the other kinds.
	for _, path := range []string{
		Mount + "/" + app + "/2026.1218.1", Mount + "/" + app + "/latest.jsonx", Mount + "/" + app + "/latest/x",
		Mount + "/" + app, Mount, "/artifacts/api/repositories/apk/apks", "/artifacts/api/repositories/apk/apks/" + app + "/versions",
		"/artifacts/daemons/x/latest", "/artifacts/apk/%71its/latest",
	} {
		if res, _ := withCookie(t, env, "GET", path, testkit.LiveSession); res.StatusCode != 401 {
			t.Errorf("a session opened %s: %d", path, res.StatusCode)
		}
	}
	// A person's role opens nothing else of this wire either (the explorer
	// API is not in this test's service: internal/contracts holds its roles).
	for _, path := range []string{"/" + app + "/2026.1218.1"} {
		if res, _ := get(t, env, "GET", path, person); res.StatusCode != 403 {
			t.Errorf("a person read %s: %d", path, res.StatusCode)
		}
	}
	// A session writes nothing (the cookie opens only GET and HEAD there: 401), and neither does a person.
	if res, _ := withCookie(t, env, "PUT", Mount+"/"+app+"/latest", testkit.LiveSession); res.StatusCode != 401 {
		t.Errorf("a write with a session: %d", res.StatusCode)
	}
	if res, _ := put(t, env, "/"+app+"/3.0", person, []byte("x"), "1", certHex, false); res.StatusCode != 403 {
		t.Errorf("a person publishes: %d", res.StatusCode)
	}

	// An unknown name, by bearer and by session.
	want := "no apk named nothing is published"
	for _, path := range []string{"/nothing/latest", "/nothing/latest.json"} {
		if res, out := get(t, env, "GET", path, person); res.StatusCode != 404 || out != want {
			t.Errorf("%s for a person: %d %q", path, res.StatusCode, out)
		}
		if res, out := withCookie(t, env, "GET", Mount+path, testkit.LiveSession); res.StatusCode != 404 || out != want {
			t.Errorf("%s for a session: %d %q", path, res.StatusCode, out)
		}
	}
	// Other methods on the latest paths: DELETE is the wire's 405, the
	// rest its 404; PUT stays the refused version.
	if res, _ := get(t, env, "DELETE", "/"+app+"/latest", ci); res.StatusCode != 405 {
		t.Errorf("DELETE latest: %d", res.StatusCode)
	}
	if res, _ := get(t, env, "POST", "/"+app+"/latest.json", env.Idp.Admin(t)); res.StatusCode != 404 {
		t.Errorf("POST latest.json: %d", res.StatusCode)
	}
}

// The session pattern of the gate and the route of this family are one rule.
func TestLatestPathIsTheSessionPattern(t *testing.T) {
	if len(ingress.SessionPatterns) != 1 {
		t.Fatalf("session patterns: %v", ingress.SessionPatterns)
	}
	gate := ingress.SessionPatterns[0]
	for _, name := range []string{"a", "qits-landing-kotlinapp", "a.b_c-d", "0", strings.Repeat("a", 64), strings.Repeat("a", 65), "A", "-a", ".a", "a%2fb", "a/b", ""} {
		for _, suffix := range []string{"/latest", "/latest.json", "/latestjson", "/latest.json/", "/1.0"} {
			path := Mount + "/" + name + suffix
			if got, want := gate.MatchString(path), latestPath.MatchString(path); got != want {
				t.Errorf("%s: the gate says %v, the route %v", path, got, want)
			}
		}
	}
}
