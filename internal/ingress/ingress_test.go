package ingress

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/auth"
)

func TestAmbiguous(t *testing.T) {
	for raw, want := range map[string]bool{
		"/artifacts/maven/maven/a/b.jar":   false,
		"/artifacts/npm/npm/@scope%2fname": false,
		"/artifacts/npm/npm/@scope%2Fname": false,
		// Every spelling the Java service takes reaches the family.
		"/artifacts/npm/npm/@scope%2fname%2fx":                                   false,
		"/artifacts/npm/npm/a%2fb":                                               false,
		"/artifacts/docs/docs/%40qits%2Fui":                                      false,
		"/artifacts/docs/docs/%40qits%2fui/-/1.0/alpha%2Ffirst%2Fuser-story.md":  false,
		"/artifacts/sboms/npm/%40contract%2Fcontract-scoped/-/2100.2.0":          false,
		"/artifacts/content-hashes/npm/%40qits%2Fui/-/newest":                    false,
		"/artifacts/content-hashes/maven/eu.wohlben.qits%3Acontract/-/1.0":       false,
		"/artifacts/api/repositories/npm/packages/%40contract%2Fscoped/versions": false,
		// Traversal stays refused, also behind an escaped slash.
		"/artifacts/docs/docs/a%2f..%2fb":          true,
		"/artifacts/docs/docs/a%2F%2E%2E%2Fb":      true,
		"/artifacts/docs/docs/a%2f%2e%2fb":         true,
		"/artifacts/docs/docs/..%2fb":              true,
		"/artifacts/docs/docs/a%2f..":              true,
		"/artifacts/docs/docs/site/-/1/%2e%2e%2fx": true,
		"/artifacts/docs/docs/a%2f.%2E%2fb":        true,
		"/artifacts/docs/docs/%40qits%2Fui%5c..":   true,
		"/artifacts/docs/docs/a%2f%5C%2fb":         true,
		// An escaped slash that makes an empty segment.
		"/artifacts/docs/docs/a%2f":     true,
		"/artifacts/docs/docs/%2fa":     true,
		"/artifacts/docs/docs/a%2f%2fb": true,
		"/artifacts/docs/docs/%2F":      true,
		// A double escape is no slash to anybody.
		"/artifacts/docs/docs/a%252fb":      false,
		"/artifacts/../x":                   true,
		"/artifacts/./x":                    true,
		"/artifacts/%2e%2e/x":               true,
		"/artifacts/%2E./x":                 true,
		"/artifacts/a%5Cb":                  true,
		`/artifacts/a\b`:                    true,
		"/artifacts/.../x":                  false,
		"/artifacts/a..b/x":                 false,
		"/v2/qits/app/manifests/sha256:abc": false,
		"/artifacts/go/go/m/@v/v1.0.0.zip":  false,
	} {
		if got := Ambiguous(raw); got != want {
			t.Errorf("Ambiguous(%q) = %v, want %v", raw, got, want)
		}
	}
}

func TestSessionPathsMatchOnlyTheCanonicalSpelling(t *testing.T) {
	for path, want := range map[string]bool{
		"/artifacts/q/openapi":           true,
		"/artifacts/q/openapi/x":         false,
		"/artifacts/q/swagger-ui":        true,
		"/artifacts/q/swagger-ui/a.css":  true,
		"/artifacts/docs/docs/s/-/1/a":   true,
		"/artifacts/docs":                true,
		"/artifacts/docsx":               false,
		"/docs/@qits/ui/-/1/":            true,
		"/docs/api/sites":                true,
		"/docsx":                         false,
		"/artifacts/q/%6fpenapi":         false,
		"/artifacts//q/openapi":          false,
		"/artifacts/maven/maven/x":       false,
		"/artifacts/docs/docs/a%20b.png": true,
	} {
		r := httptest.NewRequest("GET", path, nil)
		if got := matches(r, SessionPaths); got != want {
			t.Errorf("matches(%q) = %v, want %v", path, got, want)
		}
	}
}

func TestWrapRefusesToBuildAnOpenGate(t *testing.T) {
	for name, o := range map[string]Options{
		"no gate":      {Sessions: &auth.SessionGate{}},
		"no validator": {Gate: &auth.Normalizer{}, Sessions: &auth.SessionGate{}},
		"no sessions":  {Gate: &auth.Normalizer{Validator: &auth.Validator{}}},
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: Wrap built a gate", name)
				}
			}()
			Wrap(http.NotFoundHandler(), o)
		}()
	}
}

func TestAuthorityKeepsOnlyHostCharacters(t *testing.T) {
	if got := Authority(`reg.example:8443", evil="x`); got != "reg.example:8443evilx" {
		t.Errorf("%q", got)
	}
}

// The guard without the gate in front (a handler tested on its own): the
// answers the gate otherwise gives first.
func TestGuardOnItsOwn(t *testing.T) {
	g := &PublishGuard{Validator: &auth.Validator{IdpURL: "http://127.0.0.1:1/idp"}}
	g.Claim(Surface{Prefix: "/artifacts/maven/", Methods: []string{"PUT"}})
	g.Claim(Surface{Prefix: "/v2/", Methods: []string{"POST", "PATCH", "PUT"}, Challenge: func(*http.Request) string { return `Bearer realm="r"` },
		Refuse: func(w http.ResponseWriter, _ *http.Request, status int, message string) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte("oci:" + message))
		}})
	reached := false
	h := g.Middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	for _, c := range []struct {
		name, method, path, authorization string
		status                            int
		body, challenge                   string
	}{
		{"Basic", "PUT", "/artifacts/maven/x", "Basic eDp5", 401, "a publish takes a CI run's bearer token, not a Basic credential\n", ""},
		{"basic in lower case", "PUT", "/artifacts/maven/x", "basic eDp5", 401, "a publish takes a CI run's bearer token, not a Basic credential\n", ""},
		{"nothing", "PUT", "/artifacts/maven/x", "", 401, "only a CI run publishes; this publish carried no credential\n", ""},
		{"a bearer that is no JWT", "PUT", "/artifacts/maven/x", "Bearer qits-ci", 401, "only a CI run publishes; this publish carried no credential\n", ""},
		{"nothing, on /v2/", "POST", "/v2/a/blobs/uploads/", "", 401, "oci:only a CI run publishes; this publish carried no credential", `Bearer realm="r"`},
		{"Basic, on /v2/", "PUT", "/v2/a/manifests/x", "Basic eDp5", 401, "oci:a publish takes a CI run's bearer token, not a Basic credential", ""},
	} {
		reached = false
		r := httptest.NewRequest(c.method, c.path, nil)
		if c.authorization != "" {
			r.Header.Set("Authorization", c.authorization)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != c.status || w.Body.String() != c.body || w.Header().Get("WWW-Authenticate") != c.challenge || w.Header().Get("Connection") != "close" || reached {
			t.Errorf("%s: %d %q challenge=%q connection=%q reached=%v", c.name, w.Code, w.Body.String(), w.Header().Get("WWW-Authenticate"), w.Header().Get("Connection"), reached)
		}
	}
	// What is no publish passes untouched, with no credential check.
	for _, c := range [][2]string{{"GET", "/artifacts/maven/x"}, {"DELETE", "/v2/a/manifests/x"}, {"PUT", "/artifacts/api/repositories/x"}, {"PUT", "/artifacts/mavenx"}} {
		reached = false
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(c[0], c[1], nil))
		if !reached {
			t.Errorf("%s %s was judged as a publish", c[0], c[1])
		}
	}
	// A claims set the gate left is trusted for the same token only.
	r := httptest.NewRequest("PUT", "/artifacts/maven/x", nil)
	r.Header.Set("Authorization", "Bearer a.b.c")
	r = r.WithContext(auth.WithClaims(r.Context(), &auth.Claims{Raw: "a.b.c", Subject: "run-7", Groups: []string{RoleCIRun}}))
	reached = false
	var publisher string
	g.Middleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		reached, publisher = true, Publisher(r.Context()).Subject
	})).ServeHTTP(httptest.NewRecorder(), r)
	if !reached || publisher != "run-7" {
		t.Errorf("a CI run was not let through: %v %q", reached, publisher)
	}
}

func TestSessionPatternsMatchOnlyTheNewestAPK(t *testing.T) {
	for path, want := range map[string]bool{
		"/artifacts/apk/qits-landing-kotlinapp/latest":      true,
		"/artifacts/apk/qits-landing-kotlinapp/latest.json": true,
		"/artifacts/apk/a.b_c-0/latest":                     true,
		"/artifacts/apk/qits-landing-kotlinapp/1.0":         false,
		"/artifacts/apk/qits-landing-kotlinapp/latest/":     false,
		"/artifacts/apk/qits-landing-kotlinapp/latestjson":  false,
		"/artifacts/apk/qits-landing-kotlinapp":             false,
		"/artifacts/apk/":                                   false,
		"/artifacts/apk/A/latest":                           false,
		"/artifacts/apk/a/b/latest":                         false,
		"/artifacts/apk/%61/latest":                         false,
		"/artifacts/apk//latest":                            false,
		"/artifacts//apk/a/latest":                          false,
		"/artifacts/daemons/a/latest":                       false,
		"/artifacts/public/apk/a/latest":                    false,
		"/artifacts/api/repositories/apk/apks":              false,
	} {
		r := httptest.NewRequest("GET", path, nil)
		if got := matchesPattern(r, SessionPatterns); got != want {
			t.Errorf("matchesPattern(%q) = %v, want %v", path, got, want)
		}
	}
}
