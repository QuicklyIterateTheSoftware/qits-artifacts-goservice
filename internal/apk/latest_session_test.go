package apk

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
	"qits.wohlben.eu/qits-integrations-golib/auth"
)

// sessionIdp is the way to the fake idp for the gate's session check: it
// passes each question on in mode "ok", and otherwise fails or answers as the
// mode says.
type sessionIdp struct {
	mu      sync.Mutex
	mode    string
	expires time.Time // of the session mode "expiring" answers
}

func (s *sessionIdp) set(mode string) { s.mu.Lock(); defer s.mu.Unlock(); s.mode = mode }

func (s *sessionIdp) RoundTrip(r *http.Request) (*http.Response, error) {
	s.mu.Lock()
	mode, expires := s.mode, s.expires
	s.mu.Unlock()
	answer := func(status int, contentType, body string) (*http.Response, error) {
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {contentType}},
			Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	}
	switch mode {
	case "ok":
		return http.DefaultTransport.RoundTrip(r)
	case "expiring":
		return answer(200, "application/json", `{"userId":"u-1","username":"tester","expiresAt":"`+
			expires.UTC().Format(time.RFC3339Nano)+`"}`)
	case "not found":
		return answer(404, "application/json", `{"error":"not_found"}`)
	case "unreachable":
		return nil, errors.New("connection refused")
	case "timeout":
		<-r.Context().Done()
		return nil, r.Context().Err()
	case "500":
		return answer(500, "text/plain", "broken")
	case "503":
		return answer(503, "text/plain", "away")
	case "429":
		return answer(429, "text/plain", "slow down")
	case "401":
		return answer(401, "text/plain", "not your API")
	case "html":
		return answer(200, "text/html", "<html>login page</html>")
	}
	return nil, errors.New("no such mode: " + mode)
}

// latestWithAPK is a service with one published apk, whose session check goes
// to the fake idp through idp and reads clock.
func latestWithAPK(t *testing.T, idp *sessionIdp, c *clock) *testkit.Env {
	t.Helper()
	env := testkit.Start(t, testkit.Options{
		Families: []app.Family{repositories.Family(), Family()},
		Sessions: func(g *auth.SessionGate) {
			g.HTTPClient = &http.Client{Transport: idp, Timeout: 200 * time.Millisecond}
			g.RetryWindow = time.Millisecond
			g.Now = c.now
		},
	})
	if res, out := put(t, env, "/an-app/1.0", env.Idp.CIRun(t), []byte("the apk"), "1", certHex, false); res.StatusCode != 201 {
		t.Fatalf("publish: %d %s", res.StatusCode, out)
	}
	return env
}

var latestPaths = []string{Mount + "/an-app/latest", Mount + "/an-app/latest.json"}

// opens checks that the cookie reads both latest paths.
func opens(t *testing.T, env *testkit.Env, when string) {
	t.Helper()
	for _, path := range latestPaths {
		for _, method := range []string{"GET", "HEAD"} {
			if res, out := withCookie(t, env, method, path, testkit.LiveSession); res.StatusCode != 200 {
				t.Fatalf("%s, %s %s: %d %q, want 200", when, method, path, res.StatusCode, out)
			}
		}
	}
}

// refused checks that the cookie gets the gate's 401 on both latest paths,
// with nothing of the apk in it, and that a browser is sent to the login.
func refused(t *testing.T, env *testkit.Env, when string) {
	t.Helper()
	for _, path := range latestPaths {
		for _, method := range []string{"GET", "HEAD"} {
			res, out := withCookie(t, env, method, path, testkit.LiveSession)
			if res.StatusCode != 401 || strings.Contains(out, "the apk") || strings.Contains(out, "sha256") ||
				res.Header.Get("ETag") != "" || res.Header.Get(HeaderVersionCode) != "" {
				t.Errorf("%s, %s %s: %d %q %v", when, method, path, res.StatusCode, out, res.Header)
			}
		}
		req, err := http.NewRequest("GET", env.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Cookie", "qits-session="+testkit.LiveSession)
		req.Header.Set("Sec-Fetch-Mode", "navigate")
		if res, out := env.Do(t, req); res.StatusCode != 302 || strings.Contains(out, "the apk") ||
			!strings.Contains(res.Header.Get("Location"), "/idp/login") {
			t.Errorf("%s, a navigation to %s: %d %q %v", when, path, res.StatusCode, out, res.Header)
		}
	}
}

// A session that has ended, was revoked or cannot be checked opens nothing.
// The library keeps the idp's yes for auth.DefaultSessionTTL (30 s), and,
// only while the idp does not answer at all, for
// auth.DefaultSessionStaleGrace (60 s) more; past that the answer is no.
func TestLatestForASessionThatCannotBeConfirmed(t *testing.T) {
	idp := &sessionIdp{}
	start := time.Now()
	c := &clock{at: start}
	env := latestWithAPK(t, idp, c)

	answered := []string{"not found", "500", "503", "429", "401", "html"}
	silent := []string{"unreachable", "timeout"}

	// A cookie the idp never confirmed.
	for _, mode := range append(append([]string(nil), answered...), silent...) {
		idp.set(mode)
		refused(t, env, "never confirmed, idp "+mode)
	}

	// A session that was live. "not found" is what the idp answers for one
	// that was revoked or logged out.
	at := start
	live := func() {
		at = at.Add(3 * time.Minute)
		c.set(at)
		idp.set("ok")
		opens(t, env, "a live session")
	}
	for _, mode := range answered {
		live()
		idp.set(mode)
		c.set(at.Add(auth.DefaultSessionTTL + time.Second))
		refused(t, env, "once live, idp "+mode)
	}
	for _, mode := range silent {
		live()
		idp.set(mode)
		c.set(at.Add(auth.DefaultSessionTTL + auth.DefaultSessionStaleGrace + time.Second))
		refused(t, env, "once live, idp "+mode)
	}

	// A session that ends: its end holds also within the time a yes is kept.
	for _, mode := range append([]string{"not found"}, silent...) {
		at = at.Add(3 * time.Minute)
		c.set(at)
		idp.mu.Lock()
		idp.mode, idp.expires = "expiring", at.Add(10*time.Second)
		idp.mu.Unlock()
		opens(t, env, "a session about to end")
		idp.set(mode)
		c.set(at.Add(11 * time.Second))
		refused(t, env, "ended, idp "+mode)
	}
}

// A live session and nothing else reads latest and latest.json: no version
// path, no other kind, and no write, also from a platform page, which the
// gate lets a cookie write from.
func TestLatestSessionOpensOnlyReadsOfLatest(t *testing.T) {
	idp := &sessionIdp{mode: "ok"}
	env := latestWithAPK(t, idp, &clock{at: time.Now()})
	opens(t, env, "a live session")

	for _, path := range []string{
		Mount + "/an-app/1.0", "/artifacts/daemons/an-app/latest", "/artifacts/daemons/an-app/1.0",
		"/artifacts/maven/releases/g/a/maven-metadata.xml", "/artifacts/maven/releases/g/a/1.0/a-1.0.apk",
	} {
		for _, method := range []string{"GET", "HEAD"} {
			if res, _ := withCookie(t, env, method, path, testkit.LiveSession); res.StatusCode != 401 {
				t.Errorf("a session, %s %s: %d, want 401", method, path, res.StatusCode)
			}
		}
	}

	paths := append([]string{Mount + "/an-app/1.0", Mount + "/an-app/2.0"}, latestPaths...)
	for _, path := range paths {
		for _, method := range []string{"PUT", "POST", "DELETE", "PATCH"} {
			// Without an Origin, and from a platform page.
			for _, origin := range []string{"", "https://qits." + testkit.Domain} {
				req, err := http.NewRequest(method, env.URL+path, strings.NewReader("other bytes"))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Cookie", "qits-session="+testkit.LiveSession)
				if origin != "" {
					req.Header.Set("Origin", origin)
				}
				req.Header.Set(HeaderVersionCode, "2")
				req.Header.Set(HeaderCertificate, certHex)
				res, out := env.Do(t, req)
				switch res.StatusCode {
				case 401, 403, 404, 405:
				default:
					t.Errorf("a session, %s %s, origin %q: %d %q", method, path, origin, res.StatusCode, out)
				}
			}
		}
	}
	// Nothing was written or removed.
	agent := env.Idp.Agent(t)
	if res, out := get(t, env, "GET", "/an-app/latest", agent); res.StatusCode != 200 || out != "the apk" {
		t.Errorf("latest after the writes: %d %q", res.StatusCode, out)
	}
	if res, _ := get(t, env, "GET", "/an-app/2.0", agent); res.StatusCode != 404 {
		t.Errorf("a version was written: %d", res.StatusCode)
	}
}
