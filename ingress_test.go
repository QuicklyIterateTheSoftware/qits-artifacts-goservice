package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/families"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// A route behind the gate. Nothing is stored there, so the family's own 404
// (admitted) means the gate let the request through: the gate itself answers
// only 400, 401, 403 and 503.
const (
	mavenFile = "/artifacts/maven/maven/a/b/1/b-1.jar"
	admitted  = http.StatusNotFound
)

const gate401 = `{"errors":[{"code":"UNAUTHORIZED","detail":null,"message":"authentication required"}]}` + "\n"

// echo shows a handler what the gate lets through.
var echo = app.Family{Name: "echo", Register: func(mux app.Mux, d *app.Deps) {
	mux.HandleFunc("GET /artifacts/api/echo", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "user=%v roles=%v authorization=%s", r.Header["X-Qits-User"], r.Header["X-Qits-Roles"], r.Header.Get("Authorization"))
	})
}}

func gated(t *testing.T) *testkit.Env {
	return testkit.Start(t, testkit.Options{Families: append(families.All(), echo)})
}

func call(t *testing.T, env *testkit.Env, method, path string, headers ...string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, env.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	return env.Do(t, req)
}

func host(env *testkit.Env) string { return strings.TrimPrefix(env.URL, "http://") }

// Every credential form the Java gate takes, and every form it refuses.
func TestEveryCredentialForm(t *testing.T) {
	env := gated(t)
	agent := env.Idp.Agent(t)
	for _, c := range []struct {
		name, authorization string
		want                int
		invalid             bool // the 401 says error="invalid_token"
	}{
		{"no credential", "", 401, false},
		{"a scheme the gate does not know", "Negotiate abc", 401, false},
		{"Bearer JWT", "Bearer " + agent, admitted, false},
		{"bearer in lower case", "bearer " + agent, admitted, false},
		{"Bearer JWT, expired", "Bearer " + env.Idp.Mint(t, []string{testkit.RoleAgent}, map[string]any{"exp": 1}), 401, true},
		{"Bearer JWT, another audience", "Bearer " + env.Idp.Mint(t, []string{testkit.RoleAgent}, map[string]any{"aud": "other"}), 401, true},
		{"Bearer JWT, another issuer", "Bearer " + env.Idp.Mint(t, []string{testkit.RoleAgent}, map[string]any{"iss": "https://elsewhere/idp"}), 401, true},
		{"Bearer JWT, signature cut", "Bearer " + agent[:len(agent)-6], 401, true},
		{"Bearer qits_tok_", "Bearer " + testkit.LiveToken, admitted, false},
		{"Bearer qits_tok_, unknown", "Bearer qits_tok_dead", 401, true},
		{"Basic <any user>:qits_tok_", testkit.Basic("anyone", testkit.LiveToken), admitted, false},
		{"Basic oauth2:<JWT>", testkit.Basic("oauth2", agent), admitted, false},
		{"Basic client id and secret", testkit.Basic(testkit.GrantClientID, testkit.GrantClientSecret), admitted, false},
		{"Basic, a pair the idp refuses", testkit.Basic("nobody", "nothing"), 401, true},
	} {
		var headers []string
		if c.authorization != "" {
			headers = []string{"Authorization", c.authorization}
		}
		res, body := call(t, env, "GET", mavenFile, headers...)
		if res.StatusCode != c.want {
			t.Errorf("%s: %d %s, want %d", c.name, res.StatusCode, body, c.want)
			continue
		}
		if c.want == admitted && !strings.HasPrefix(body, "no such artifact") {
			t.Errorf("%s: the 404 is not the Maven family's: %s", c.name, body)
		}
		if c.want != 401 {
			continue
		}
		bearer := `Bearer realm="http://` + host(env) + `/token",service="` + host(env) + `"`
		if c.invalid {
			bearer += `,error="invalid_token"`
		}
		got := res.Header.Values("Www-Authenticate")
		if len(got) != 2 || got[0] != bearer || got[1] != `Basic realm="`+host(env)+`"` {
			t.Errorf("%s: challenges %q", c.name, got)
		}
		if body != gate401 || res.Header.Get("Content-Type") != "application/json; charset=utf-8" {
			t.Errorf("%s: body %q (%s)", c.name, body, res.Header.Get("Content-Type"))
		}
	}
}

// A token and a client pair are asked of the idp once, then come from the cache.
func TestIdpAnswersAreCached(t *testing.T) {
	env := gated(t)
	for range 3 {
		if res, _ := call(t, env, "GET", mavenFile, "Authorization", "Bearer "+testkit.LiveToken); res.StatusCode != admitted {
			t.Fatalf("token: %d", res.StatusCode)
		}
		if res, _ := call(t, env, "GET", mavenFile, "Authorization", testkit.Basic(testkit.GrantClientID, testkit.GrantClientSecret)); res.StatusCode != admitted {
			t.Fatalf("client pair: %d", res.StatusCode)
		}
	}
	if n := env.Idp.Introspections.Load(); n != 1 {
		t.Errorf("the token was introspected %d times", n)
	}
	if n := env.Idp.Grants.Load(); n != 1 {
		t.Errorf("the client pair was granted %d times", n)
	}
}

// The handler sees the caller as a Bearer JWT, whatever was sent, and never
// an X-Qits-* header from outside.
func TestTheHandlerSeesABearerAndNoForgedIdentity(t *testing.T) {
	env := gated(t)
	res, body := call(t, env, "GET", "/artifacts/api/echo", "Authorization", testkit.Basic("x", testkit.LiveToken),
		"X-Qits-User", "root", "X-Qits-Roles", "qits:system")
	if res.StatusCode != 200 || !strings.HasPrefix(body, "user=[] roles=[] authorization=Bearer eyJ") {
		t.Fatalf("%d %s", res.StatusCode, body)
	}
}

func TestHealthIsAnonymous(t *testing.T) {
	env := gated(t)
	for _, path := range []string{"/artifacts/q/health", "/artifacts/q/health/live", "/artifacts/q/health/ready", "/artifacts/q/health/started"} {
		res, body := call(t, env, "GET", path)
		if res.StatusCode != 200 || !strings.Contains(body, `"status":"UP"`) {
			t.Errorf("%s: %d %s", path, res.StatusCode, body)
		}
	}
	// Nothing else under /artifacts/q is.
	if res, _ := call(t, env, "GET", "/artifacts/q/openapi"); res.StatusCode != 401 {
		t.Errorf("the API document without a credential: %d", res.StatusCode)
	}
}

// docker login: the 401 on /v2/ names /token as the realm, and /token turns
// a client pair into a token.
func TestDockerLogin(t *testing.T) {
	env := gated(t)
	res, _ := call(t, env, "GET", "/v2/")
	if res.StatusCode != 401 || !strings.HasPrefix(res.Header.Get("Www-Authenticate"), `Bearer realm="http://`+host(env)+`/token",service=`) {
		t.Fatalf("/v2/: %d %q", res.StatusCode, res.Header.Values("Www-Authenticate"))
	}
	res, body := call(t, env, "GET", "/token?service="+host(env)+"&scope=repository:qits/app:pull", "Authorization", testkit.Basic(testkit.GrantClientID, testkit.GrantClientSecret))
	var got struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
		IssuedAt    string `json:"issued_at"`
	}
	if res.StatusCode != 200 || json.Unmarshal([]byte(body), &got) != nil || got.Token == "" || got.Token != got.AccessToken || got.ExpiresIn <= 0 || got.IssuedAt == "" {
		t.Fatalf("/token: %d %s", res.StatusCode, body)
	}
	// The token it gave opens /v2/.
	if res, body := call(t, env, "GET", "/v2/", "Authorization", "Bearer "+got.Token); res.StatusCode != 200 || body != "{}" {
		t.Errorf("/v2/ with the token: %d %s", res.StatusCode, body)
	}
	if res, _ := call(t, env, "POST", "/token", "Authorization", testkit.Basic(testkit.GrantClientID, testkit.GrantClientSecret)); res.StatusCode != 200 {
		t.Errorf("POST /token: %d", res.StatusCode)
	}
	res, body = call(t, env, "GET", "/token")
	if res.StatusCode != 401 || res.Header.Get("Www-Authenticate") != `Basic realm="`+host(env)+`"` || !strings.Contains(body, "client credentials required") {
		t.Errorf("/token with no credential: %d %q %s", res.StatusCode, res.Header.Values("Www-Authenticate"), body)
	}
	if res, body := call(t, env, "GET", "/token", "Authorization", testkit.Basic("nobody", "nothing")); res.StatusCode != 401 || !strings.Contains(body, "refused these credentials") {
		t.Errorf("/token with a refused pair: %d %s", res.StatusCode, body)
	}
}

// /v1 and below answer 404 to everybody, with no challenge: a 401 there makes
// skopeo take the service for a V1 registry (qits-5117). What only starts
// with the same letters still needs a credential.
func TestThereIsNoV1Registry(t *testing.T) {
	env := gated(t)
	for name, headers := range map[string][]string{
		"no credential":       nil,
		"a CI run":            {"Authorization", "Bearer " + env.Idp.CIRun(t)},
		"an unknown token":    {"Authorization", "Bearer qits_tok_dead"},
		"a browser":           {"Accept", "text/html"},
		"a browser session":   {"Cookie", "qits-session=" + testkit.LiveSession},
		"skopeo's own header": {"Docker-Distribution-Api-Version", "registry/2.0"},
	} {
		for _, c := range [][2]string{{"GET", "/v1/_ping"}, {"GET", "/v1"}, {"GET", "/v1/"}, {"GET", "/v1/repositories/qits/app/images"}, {"HEAD", "/v1/_ping"}, {"PUT", "/v1/repositories/qits/app/"}} {
			res, body := call(t, env, c[0], c[1], headers...)
			if res.StatusCode != 404 || len(res.Header.Values("Www-Authenticate")) != 0 || c[0] != "HEAD" && body != "There is no V1 registry here. The registry API is at /v2/.\n" {
				t.Errorf("%s, %s %s: %d %q %s", name, c[0], c[1], res.StatusCode, res.Header.Values("Www-Authenticate"), body)
			}
		}
	}
	for _, path := range []string{"/v1x", "/v10/_ping", "/x/v1/_ping", "/v2/"} {
		if res, _ := call(t, env, "GET", path); res.StatusCode != 401 {
			t.Errorf("%s with no credential: %d", path, res.StatusCode)
		}
	}
	if res, _ := call(t, env, "GET", "/v1/../v2/"); res.StatusCode != 400 {
		t.Errorf("a dot segment below /v1: %d", res.StatusCode)
	}
}

// /artifacts/token: behind the gate it can only answer its Basic challenge.
func TestRegistryTokenEndpoint(t *testing.T) {
	env := gated(t)
	res, body := call(t, env, "GET", "/artifacts/token", "Authorization", "Bearer "+env.Idp.Agent(t))
	if res.StatusCode != 401 || res.Header.Get("Www-Authenticate") != `Basic realm="`+host(env)+`"` ||
		body != `{"errors":[{"code":"UNAUTHORIZED","message":"client credentials required"}]}` {
		t.Fatalf("%d %q %s", res.StatusCode, res.Header.Values("Www-Authenticate"), body)
	}
}

// The browser session cookie opens the session paths for a read, and nothing else.
func TestSessionCookie(t *testing.T) {
	env := gated(t)
	live, dead := "qits-session="+testkit.LiveSession, "qits-session=gone"
	login := "https://idp.qits." + testkit.Domain + "/idp/login?"
	if res, body := call(t, env, "GET", "/artifacts/q/openapi", "Cookie", live); res.StatusCode != 200 || !strings.Contains(body, "openapi: 3.1.0") {
		t.Errorf("the API document with a session: %d", res.StatusCode)
	}
	// Nothing is published: the docs family's own 404 says the session opened the path.
	if res, body := call(t, env, "GET", "/artifacts/docs/docs/site/-/1.0/a.png", "Cookie", live); res.StatusCode != 404 || body == gate401 {
		t.Errorf("a docs file with a session: %d %s", res.StatusCode, body)
	}
	if res, _ := call(t, env, "GET", "/artifacts/q/swagger-ui/index.html", "Cookie", live); res.StatusCode != 200 {
		t.Errorf("swagger-ui with a session: %d", res.StatusCode)
	}
	for _, path := range []string{mavenFile, "/artifacts/api/repositories", "/v2/", "/artifacts/npm/npm/x"} {
		if res, _ := call(t, env, "GET", path, "Cookie", live); res.StatusCode != 401 {
			t.Errorf("a session opened %s: %d", path, res.StatusCode)
		}
	}
	// A session gives no identity: a write it cannot make.
	if res, body := call(t, env, "PUT", "/artifacts/docs/docs/site/-/1.0", "Cookie", live); res.StatusCode != 403 || !strings.HasPrefix(body, "A session cookie opens") {
		t.Errorf("a write with a session: %d %s", res.StatusCode, body)
	}
	// A dead session: a page goes to the login, a script is told where it is,
	// anything else gets the challenge.
	res, _ := call(t, env, "GET", "/artifacts/q/openapi", "Cookie", dead, "Accept", "text/html")
	if res.StatusCode != 302 || !strings.HasPrefix(res.Header.Get("Location"), login) || !strings.HasSuffix(res.Header.Get("Location"), "return_path=%2Fartifacts%2Fq%2Fopenapi") {
		t.Errorf("a page with a dead session: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	res, body := call(t, env, "GET", "/artifacts/q/openapi", "Cookie", dead, "Sec-Fetch-Mode", "cors")
	var refusal struct{ Error, Login string }
	if res.StatusCode != 401 || json.Unmarshal([]byte(body), &refusal) != nil || refusal.Error != "authentication required" || !strings.HasPrefix(refusal.Login, login) || res.Header.Get("Www-Authenticate") != "" {
		t.Errorf("a script with a dead session: %d %s %q", res.StatusCode, body, res.Header.Values("Www-Authenticate"))
	}
	if res, body := call(t, env, "GET", "/artifacts/q/openapi", "Cookie", dead); res.StatusCode != 401 || body != gate401 {
		t.Errorf("curl with a dead session: %d %s", res.StatusCode, body)
	}
	// A browser with nothing at all never meets a Basic challenge.
	res, _ = call(t, env, "GET", mavenFile, "Accept", "text/html")
	if res.StatusCode != 302 || res.Header.Get("Www-Authenticate") != "" {
		t.Errorf("a page with no credential: %d %q", res.StatusCode, res.Header.Values("Www-Authenticate"))
	}
}

func TestCORS(t *testing.T) {
	env := gated(t)
	origin := "https://projects.qits." + testkit.Domain
	res, _ := call(t, env, "OPTIONS", mavenFile, "Origin", origin, "Access-Control-Request-Method", "GET", "Access-Control-Request-Headers", "authorization")
	if res.StatusCode != 204 || res.Header.Get("Access-Control-Allow-Origin") != origin {
		t.Errorf("preflight: %d %q", res.StatusCode, res.Header.Get("Access-Control-Allow-Origin"))
	}
	res, _ = call(t, env, "GET", mavenFile, "Origin", origin, "Authorization", "Bearer "+env.Idp.Agent(t))
	if res.StatusCode != admitted || res.Header.Get("Access-Control-Allow-Origin") != origin {
		t.Errorf("a read from the platform: %d %q", res.StatusCode, res.Header.Get("Access-Control-Allow-Origin"))
	}
	res, _ = call(t, env, "OPTIONS", mavenFile, "Origin", "https://evil.example", "Access-Control-Request-Method", "GET")
	if res.StatusCode != 401 || res.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("preflight from another site: %d %q", res.StatusCode, res.Header.Get("Access-Control-Allow-Origin"))
	}
}

func TestAmbiguousPathsAreRefused(t *testing.T) {
	env := gated(t)
	bearer := "Bearer " + env.Idp.Agent(t)
	for _, path := range []string{
		"/artifacts/maven/maven/%2e%2e/x", "/artifacts/maven/maven/a%5cb", "/artifacts/q/health/%2e%2e/openapi",
		// A dot segment behind an escaped slash, and an empty segment made by one.
		"/artifacts/maven/maven/a%2F..%2Fb", "/artifacts/docs/docs/site/-/1/a%2f%2E%2e%2fb", "/artifacts/docs/docs/%40qits%2F",
		"/artifacts/sboms/npm/x%2f..%2f..%2fdocker/-/1", "/artifacts/content-hashes/npm/..%2Fmaven/-/newest",
	} {
		res, body := call(t, env, "GET", path, "Authorization", bearer)
		if res.StatusCode != 400 || body != "The path holds a dot segment or an escaped slash.\n" {
			t.Errorf("%s: %d %s", path, res.StatusCode, body)
		}
	}
	// Every spelling of a name or a file path that the Java service takes
	// reaches its family: nothing is stored, so each family answers its own 404.
	for _, path := range []string{
		"/artifacts/npm/npm/@scope%2fname",
		"/artifacts/npm/npm/%40scope%2Fname",
		"/artifacts/docs/docs/%40qits%2Fui",
		"/artifacts/docs/docs/%40qits%2Fui/-/1.0/alpha%2Ffirst-story%2Fuser-story.md",
		"/artifacts/sboms/npm/%40contract%2Fcontract-scoped/-/2100.2.0",
		"/artifacts/content-hashes/npm/%40qits%2Fui/-/newest",
		"/artifacts/content-hashes/maven/eu.wohlben.qits%3Acontract-maven/-/1.0",
	} {
		res, body := call(t, env, "GET", path, "Authorization", bearer)
		if res.StatusCode != 404 {
			t.Errorf("%s: %d %s, want the family's 404", path, res.StatusCode, body)
		}
	}
	// An escaped slash never opens a path without a credential.
	for _, path := range []string{"/artifacts/q/health%2Fready", "/artifacts/docs/docs/%40qits%2Fui"} {
		if res, _ := call(t, env, "GET", path); res.StatusCode != 401 {
			t.Errorf("%s with no credential: %d", path, res.StatusCode)
		}
	}
	if res, _ := call(t, env, "GET", "/artifacts/docs/docs/%40qits%2Fui/-/1.0/a.png", "Cookie", "qits-session="+testkit.LiveSession); res.StatusCode != 401 {
		t.Errorf("a session opened a path with an escaped slash: %d", res.StatusCode)
	}
}

// Only a CI run publishes. Each family answers a refusal in its own shape.
func TestPublishGuard(t *testing.T) {
	env := gated(t)
	agent, ci := "Bearer "+env.Idp.Agent(t), "Bearer "+env.Idp.CIRun(t)
	for _, c := range []struct {
		name, method, path, authorization string
		want                              int
		contentType, body                 string
	}{
		{"maven, agent", "PUT", mavenFile, agent, 403, "text/plain; charset=utf-8", "only a CI run publishes; agent-1 holds [qits:agent]\n"},
		{"maven, service", "PUT", mavenFile, "Bearer " + env.Idp.System(t), 403, "text/plain; charset=utf-8", "only a CI run publishes; dev-qits-ci holds [qits:system]\n"},
		{"maven, admin", "PUT", mavenFile, "Bearer " + env.Idp.Admin(t), 403, "text/plain; charset=utf-8", "only a CI run publishes; admin-1 holds [qits:admin]\n"},
		// The gate has turned the pair into the idp's JWT before the guard.
		{"maven, a client pair without the role", "PUT", mavenFile, testkit.Basic(testkit.GrantClientID, testkit.GrantClientSecret), 403, "text/plain; charset=utf-8", "only a CI run publishes; test-subject holds [qits:agent]\n"},
		{"a path no route serves", "PUT", "/artifacts/maven/", agent, 403, "text/plain; charset=utf-8", "only a CI run publishes; agent-1 holds [qits:agent]\n"},
		{"go", "PUT", "/artifacts/go/go/m/@v/v1.0.0.zip", agent, 403, "text/plain; charset=utf-8", "only a CI run publishes; agent-1 holds [qits:agent]\n"},
		{"docs", "PUT", "/artifacts/docs/docs/site/-/1", agent, 403, "text/plain; charset=utf-8", "only a CI run publishes; agent-1 holds [qits:agent]\n"},
		{"sboms", "PUT", "/artifacts/sboms/docker/x/-/1", agent, 403, "text/plain; charset=utf-8", "only a CI run publishes; agent-1 holds [qits:agent]\n"},
		{"daemons", "PUT", "/artifacts/daemons/x/1", agent, 403, "text/plain; charset=utf-8", "only a CI run publishes; agent-1 holds [qits:agent]\n"},
		{"npm", "PUT", "/artifacts/npm/npm/x", agent, 403, "application/json", `{"error":"only a CI run publishes; agent-1 holds [qits:agent]"}`},
		{"oci", "POST", "/v2/qits/app/blobs/uploads/", agent, 403, "application/json", `{"errors":[{"code":"DENIED","message":"only a CI run publishes; agent-1 holds [qits:agent]"}]}`},
		{"oci, PATCH", "PATCH", "/v2/qits/app/blobs/uploads/s", agent, 403, "application/json", `{"errors":[{"code":"DENIED","message":"only a CI run publishes; agent-1 holds [qits:agent]"}]}`},
	} {
		res, body := call(t, env, c.method, c.path, "Authorization", c.authorization)
		if res.StatusCode != c.want || body != c.body || res.Header.Get("Content-Type") != c.contentType {
			t.Errorf("%s: %d %q %q", c.name, res.StatusCode, res.Header.Get("Content-Type"), body)
		}
		if !res.Close {
			t.Errorf("%s: the refusal did not close the connection", c.name)
		}
		if res.Header.Get("Www-Authenticate") != "" {
			t.Errorf("%s: a refusal with a known caller carries a challenge", c.name)
		}
	}
	// A CI run passes the guard: the family answers. The bodies are empty
	// or name no artifact, so each family refuses in its own words, or
	// stores (Maven takes an empty file; the registry opens an upload).
	for _, c := range []struct {
		method, path string
		want         int
		body         string // a part of the family's answer
	}{
		{"PUT", mavenFile, 201, ""},
		{"PUT", "/artifacts/npm/npm/x", 400, "the publish request carried no body"},
		{"PUT", "/artifacts/go/go/m/@v/v1.0.0.zip", 400, "invalid module path m"},
		{"PUT", "/artifacts/docs/docs/site/-/1", 400, "an empty body is not a docs bundle"},
		{"PUT", "/artifacts/sboms/docker/x/-/1", 400, "an empty body is not an sbom document"},
		{"PUT", "/artifacts/daemons/x/1", 400, "an empty body is not a daemon binary"},
		{"POST", "/v2/qits/app/blobs/uploads/", 202, ""},
		{"PUT", "/v2/qits/app/manifests/latest", 400, "MANIFEST_INVALID"},
	} {
		if res, body := call(t, env, c.method, c.path, "Authorization", ci); res.StatusCode != c.want || !strings.Contains(body, c.body) {
			t.Errorf("a CI run on %s %s: %d %s, want %d %q", c.method, c.path, res.StatusCode, body, c.want, c.body)
		}
	}
	// A read is no publish: the guard does not look at it, and the registry
	// answers that it knows no such upload.
	if res, body := call(t, env, "GET", "/v2/qits/app/blobs/uploads/s", "Authorization", agent); res.StatusCode != 404 || !strings.Contains(body, "BLOB_UPLOAD_UNKNOWN") {
		t.Errorf("the upload status read: %d %s", res.StatusCode, body)
	}
	// content-hashes has no publish; a PUT there is no guard matter.
	if res, _ := call(t, env, "PUT", "/artifacts/content-hashes/maven/x/-/1", "Authorization", agent); res.StatusCode == 403 {
		t.Errorf("the guard judged a path no family claimed")
	}
}

// The idp out of reach: a credential the service cannot check is a 503, not a 401.
func TestIdpOutOfReach(t *testing.T) {
	env := testkit.Start(t, testkit.Options{Families: families.All(), IdpRetryWindow: 300 * time.Millisecond})
	known := "Bearer " + env.Idp.Agent(t)
	if res, _ := call(t, env, "GET", mavenFile, "Authorization", known); res.StatusCode != admitted {
		t.Fatal("warm-up failed")
	}
	env.Idp.Close()
	res, body := call(t, env, "GET", mavenFile, "Authorization", "Bearer qits_tok_never_seen")
	if res.StatusCode != 503 || !strings.Contains(body, "identity provider could not be reached") {
		t.Errorf("a token nobody can check: %d %s", res.StatusCode, body)
	}
	// A JWT needs no idp once its keys are known.
	if res, _ := call(t, env, "GET", mavenFile, "Authorization", known); res.StatusCode != admitted {
		t.Errorf("a JWT with the idp away: %d", res.StatusCode)
	}
}
