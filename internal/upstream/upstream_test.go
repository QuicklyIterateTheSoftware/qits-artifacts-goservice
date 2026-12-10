package upstream

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-integrations-golib/auth"
)

const (
	testPath = "/artifacts/maven/maven/a/b/1.0/b-1.0.jar"
	// testBearer is the service's own bearer: what the test client sends.
	testBearer = "Bearer own.jwt.value"
	// callerBearer is a caller's credential. It must never go upstream.
	callerBearer = "Bearer caller.jwt.value"
	testDomain   = "platform.test"
	mib          = 1 << 20
)

// fixedToken is a token source that always gives the same token.
type fixedToken string

func (f fixedToken) Token(context.Context) (string, error) { return string(f), nil }

// ownToken is the token source of the test client.
const ownToken = fixedToken("own.jwt.value")

// failingTokens is an idp that gives no token.
type failingTokens struct{}

func (failingTokens) Token(context.Context) (string, error) {
	return "", errors.New("the idp is away")
}

// withRoles is a request that passed the gate with these roles.
func withRoles(r *http.Request, roles ...string) *http.Request {
	return r.WithContext(auth.WithClaims(r.Context(), &auth.Claims{Groups: roles}))
}

// --- helpers ---

// newVolume makes an empty volume in a temp directory.
func newVolume(t *testing.T) *blobfs.Store {
	t.Helper()
	s, err := blobfs.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open volume: %v", err)
	}
	return s
}

// assertTmpEmpty fails when a temp file is left in <root>/.tmp.
func assertTmpEmpty(t *testing.T, s *blobfs.Store) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(s.Root(), ".tmp"))
	if err != nil {
		t.Fatalf("read .tmp: %v", err)
	}
	for _, e := range entries {
		t.Errorf(".tmp is not empty: %s", e.Name())
	}
}

// assertNothingStored fails when the volume holds a committed file or a
// temp file.
func assertNothingStored(t *testing.T, s *blobfs.Store) {
	t.Helper()
	assertTmpEmpty(t, s)
	files, _, err := s.TreeSize("")
	if err != nil {
		t.Fatalf("walk volume: %v", err)
	}
	if files != 0 {
		t.Errorf("the volume holds %d committed files, want 0", files)
	}
}

// java starts a fake Java service.
func java(t *testing.T, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

// newClient makes a Client for origin with a quiet log. It sends testBearer.
func newClient(t *testing.T, origin string, s *blobfs.Store) *Client {
	t.Helper()
	c, err := New(Options{Origin: origin, Domain: testDomain, Tokens: ownToken, Store: s, Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatalf("New(%q): %v", origin, err)
	}
	if c == nil {
		t.Fatalf("New(%q) returned no client", origin)
	}
	return c
}

// closedOrigin is the origin of a server that no longer listens.
func closedOrigin(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.NotFoundHandler())
	origin := srv.URL
	srv.Close()
	return origin
}

// pattern is n bytes that differ along the file.
func pattern(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*7 + i>>8)
	}
	return b
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func sha1Hex(b []byte) string {
	sum := sha1.Sum(b)
	return hex.EncodeToString(sum[:])
}

// assertUntouched fails when anything was written to the recorder.
func assertUntouched(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusOK || rec.Flushed || rec.Body.Len() != 0 || len(rec.Header()) != 0 {
		t.Errorf("the response was touched: code=%d flushed=%v body=%d bytes header=%v",
			rec.Code, rec.Flushed, rec.Body.Len(), rec.Header())
	}
}

// sendPartial answers 200 with the given framing, sends part and then cuts
// the connection.
func sendPartial(t *testing.T, w http.ResponseWriter, framing string, part []byte) {
	conn, buf, err := w.(http.Hijacker).Hijack()
	if err != nil {
		t.Errorf("hijack: %v", err)
		return
	}
	defer conn.Close()
	buf.WriteString("HTTP/1.1 200 OK\r\nContent-Type: application/octet-stream\r\n" + framing + "\r\n\r\n")
	buf.Write(part)
	buf.Flush()
}

// front is the "Go service": one handler that relays every request.
type front struct {
	srv     *httptest.Server
	commits atomic.Int32
	// done gets one value for each handled request: what the handler
	// panicked with, or nil.
	done chan any
	// err is what Relay returned, when it returned.
	err atomic.Value
}

func newFront(t *testing.T, c *Client, o blobfs.WriteOptions, commit func(*Fetched) error) *front {
	t.Helper()
	f := &front{done: make(chan any, 16)}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			p := recover()
			f.done <- p
			if p != nil {
				panic(p)
			}
		}()
		err := c.Relay(w, r, r.URL.RequestURI(), o, nil, func(got *Fetched) error {
			f.commits.Add(1)
			if commit != nil {
				return commit(got)
			}
			return nil
		})
		if err != nil {
			f.err.Store(err)
			WriteError(w, err)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// wait returns what the handler of one request ended with.
func (f *front) wait(t *testing.T) any {
	t.Helper()
	select {
	case p := <-f.done:
		return p
	case <-time.After(10 * time.Second):
		t.Fatal("the relay handler did not return")
		return nil
	}
}

// --- off ---

func TestOff(t *testing.T) {
	store := newVolume(t)
	var nilClient *Client
	for name, c := range map[string]*Client{
		"nil":          nilClient,
		"zero":         {},
		"empty origin": {Store: store},
	} {
		t.Run(name, func(t *testing.T) {
			if c.Enabled() {
				t.Error("Enabled is true")
			}
			ok, h, err := c.Exists(context.Background(), Caller{}, testPath)
			if ok || h != nil || err != nil {
				t.Errorf("Exists = %v, %v, %v; want false, nil, nil", ok, h, err)
			}
			got, err := c.Fetch(context.Background(), Caller{}, testPath, blobfs.WriteOptions{})
			if got != nil || !errors.Is(err, ErrOff) {
				t.Errorf("Fetch = %v, %v; want nil, ErrOff", got, err)
			}
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				rec := httptest.NewRecorder()
				err = c.Relay(rec, httptest.NewRequest(method, testPath, nil), testPath, blobfs.WriteOptions{}, nil,
					func(*Fetched) error { t.Error("commit was called"); return nil })
				if !errors.Is(err, ErrOff) {
					t.Errorf("Relay %s = %v; want ErrOff", method, err)
				}
				assertUntouched(t, rec)
			}
		})
	}
	assertNothingStored(t, store)
}

func TestNew(t *testing.T) {
	options := func(origin string) Options {
		return Options{Origin: origin, Domain: testDomain, Tokens: ownToken}
	}
	c, err := New(Options{})
	if c != nil || err != nil {
		t.Errorf(`New without an origin = %v, %v; want nil, nil`, c, err)
	}
	// Off needs no token source and no domain.
	if c, err := New(Options{Domain: testDomain}); c != nil || err != nil {
		t.Errorf(`New without an origin = %v, %v; want nil, nil`, c, err)
	}
	for _, bad := range []string{
		// Not an origin.
		"ftp://x", "http://x/path", "x", "http://x/", "http://", "http://x?a=b",
		"http://x#f", "http://user:pw@x", "//x", "http://x y",
		"https://registry-java.qits.platform.test/artifacts",
		// Plain http to a host that a name outside can resolve.
		"http://registry.example.com", "http://registry-java.qits.platform.test",
		"http://10.0.0.1:80", "http://192.168.1.5:8080", "http://[2001:db8::1]:8080",
		// https to a host that is not a platform host.
		"https://x", "https://evil.com", "https://qits.platform.test.evil.com",
		"https://platform.test", "https://registry.platform.test", "https://10.0.0.1",
		"https://evilqits.platform.test",
		// https on another port.
		"https://registry-java.qits.platform.test:8443",
	} {
		if c, err := New(options(bad)); err == nil || c != nil {
			t.Errorf("New(%q) = %v, %v; want an error", bad, c, err)
		}
	}
	for _, good := range []string{
		"http://dev-qits-artifacts:8080", "http://x", "http://localhost:8080",
		"http://127.0.0.1:1234", "http://[::1]:8080", "https://[::1]:8443", "https://127.0.0.1",
		"https://registry-java.qits.platform.test", "https://qits.platform.test",
	} {
		c, err := New(options(good))
		if err != nil || !c.Enabled() || c.Origin != good || c.Tokens == nil {
			t.Errorf("New(%q) = %+v, %v; want an enabled client with a token source", good, c, err)
		}
	}
}

// An https origin is checked against the platform domain. Without a domain
// no https host passes.
func TestNewHTTPSNeedsTheDomain(t *testing.T) {
	t.Setenv("QITS_DOMAIN", testDomain)
	const origin = "https://registry-java.qits.platform.test"
	if c, err := New(Options{Origin: origin, Tokens: ownToken}); err == nil || c != nil {
		t.Errorf("New(%q) without a domain = %v, %v; want an error", origin, c, err)
	}
	if c, err := New(Options{Origin: origin, Domain: "other.test", Tokens: ownToken}); err == nil || c != nil {
		t.Errorf("New(%q) for another domain = %v, %v; want an error", origin, c, err)
	}
}

// An origin with no bearer to send is refused at the start.
func TestNewRefusesAnOriginWithoutTokens(t *testing.T) {
	for _, origin := range []string{"http://dev-qits-artifacts:8080", "http://127.0.0.1:1234", "https://registry-java.qits.platform.test"} {
		c, err := New(Options{Origin: origin, Domain: testDomain, Store: nil})
		if err == nil || c != nil {
			t.Errorf("New(%q) without Tokens = %v, %v; want an error", origin, c, err)
		}
	}
}

func TestBadPath(t *testing.T) {
	var calls atomic.Int32
	srv := java(t, func(http.ResponseWriter, *http.Request) { calls.Add(1) })
	store := newVolume(t)
	c := newClient(t, srv.URL, store)
	for _, path := range []string{"", "artifacts/x", "@evil.example/x", ":9/x"} {
		if _, _, err := c.Exists(context.Background(), Caller{}, path); err == nil {
			t.Errorf("Exists(%q): no error", path)
		}
		if _, err := c.Fetch(context.Background(), Caller{}, path, blobfs.WriteOptions{}); err == nil {
			t.Errorf("Fetch(%q): no error", path)
		}
		rec := httptest.NewRecorder()
		if err := c.Relay(rec, httptest.NewRequest(http.MethodGet, "/x", nil), path, blobfs.WriteOptions{}, nil, nil); err == nil {
			t.Errorf("Relay(%q): no error", path)
		}
		assertUntouched(t, rec)
	}
	if calls.Load() != 0 {
		t.Errorf("the Java service got %d requests, want 0", calls.Load())
	}
	assertNothingStored(t, store)
}

// hostRecorder notes the host of every request that is sent.
type hostRecorder struct {
	mu    sync.Mutex
	hosts []string
}

func (h *hostRecorder) RoundTrip(r *http.Request) (*http.Response, error) {
	h.mu.Lock()
	h.hosts = append(h.hosts, r.URL.Scheme+"://"+r.URL.Host)
	h.mu.Unlock()
	return http.DefaultTransport.RoundTrip(r)
}

// A path cannot move the request, and so the bearer, to another host.
func TestPathCannotLeaveTheOrigin(t *testing.T) {
	var calls atomic.Int32
	srv := java(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if got := r.Header.Get("Authorization"); got != testBearer {
			t.Errorf("Authorization = %q, want the own bearer", got)
		}
	})
	store := newVolume(t)
	c := newClient(t, srv.URL, store)
	sent := &hostRecorder{}
	c.HTTP = &http.Client{Transport: sent}
	paths := []string{
		"//evil.example/x", "/@evil.example/x", "/\\evil.example/x", "/x@evil.example", "/.@evil.example/",
		"/x?next=http://evil.example/", "/../../evil.example/x", "/%2F%2Fevil.example/x", "/x#@evil.example",
		"/http://evil.example/x", "/:8080@evil.example/x",
	}
	for _, path := range paths {
		// An error is fine too: then nothing was sent.
		c.Exists(context.Background(), Service(), path)
		if got, err := c.Fetch(context.Background(), Service(), path, blobfs.WriteOptions{}); err == nil {
			got.Temp.Discard()
		}
		var v any
		c.GetJSON(context.Background(), Service(), path, 0, &v)
		c.Relay(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/x", nil), path, blobfs.WriteOptions{}, nil, nil)
	}
	sent.mu.Lock()
	defer sent.mu.Unlock()
	for _, host := range sent.hosts {
		if host != srv.URL {
			t.Errorf("a request went to %s, want only %s", host, srv.URL)
		}
	}
	if len(sent.hosts) == 0 || int(calls.Load()) != len(sent.hosts) {
		t.Errorf("%d requests were sent, the Java service got %d", len(sent.hosts), calls.Load())
	}
	assertNothingStored(t, store)
}

func TestCallerOf(t *testing.T) {
	// No checked claims (a browser session): no roles.
	r := httptest.NewRequest(http.MethodGet, "/x", nil)
	if got := CallerOf(r); got.service || len(got.roles) != 0 {
		t.Errorf("CallerOf without claims = %+v; want no roles", got)
	}
	// A bearer that nothing checked gives no roles.
	r.Header.Set("Authorization", callerBearer)
	if got := CallerOf(r); got.service || len(got.roles) != 0 {
		t.Errorf("CallerOf with an unchecked bearer = %+v; want no roles", got)
	}
	// The roles come from the claims the gate checked.
	got := CallerOf(withRoles(r, "qits:agent", "qits:other"))
	if got.service || len(got.roles) != 2 || got.roles[0] != "qits:agent" || got.roles[1] != "qits:other" {
		t.Errorf("CallerOf = %+v; want the two roles of the claims", got)
	}
	if who := Service(); !who.service || len(who.roles) != 0 {
		t.Errorf("Service() = %+v", who)
	}
}

// --- the credential rule ---

// seenJava is a fake Java service that notes what it was asked.
type seenJava struct {
	srv   *httptest.Server
	calls atomic.Int32
	mu    sync.Mutex
	auth  [][]string
	asked []string
}

func newSeenJava(t *testing.T) *seenJava {
	t.Helper()
	j := &seenJava{}
	j.srv = java(t, func(w http.ResponseWriter, r *http.Request) {
		j.calls.Add(1)
		j.mu.Lock()
		j.auth = append(j.auth, r.Header.Values("Authorization"))
		j.asked = append(j.asked, r.Method+" "+r.RequestURI)
		j.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			io.WriteString(w, `{"ok":true}`)
		}
	})
	return j
}

// onlyOwnBearer fails unless every request carried the own bearer, once, and
// nothing else as a credential.
func (j *seenJava) onlyOwnBearer(t *testing.T, want int) {
	t.Helper()
	j.mu.Lock()
	defer j.mu.Unlock()
	if len(j.auth) != want {
		t.Errorf("the Java service got %d requests (%v), want %d", len(j.auth), j.asked, want)
	}
	for i, got := range j.auth {
		if len(got) != 1 || got[0] != testBearer {
			t.Errorf("%s: Authorization = %q, want only the own bearer", j.asked[i], got)
		}
	}
}

// each calls the four reading methods for path as who, and returns how many
// calls it made. The request behind Relay carries the caller's own
// credential and cookie. Relay always reads for the caller of its request,
// so the service's own work has no Relay.
func each(t *testing.T, c *Client, who Caller, path string, check func(what string, err error)) int {
	t.Helper()
	ctx := context.Background()
	_, _, err := c.Exists(ctx, who, path)
	check("Exists", err)
	got, err := c.Fetch(ctx, who, path, blobfs.WriteOptions{})
	if err == nil {
		got.Temp.Discard()
	}
	check("Fetch", err)
	var v map[string]any
	check("GetJSON", c.GetJSON(ctx, who, path, 0, &v))
	if who.service {
		return 3
	}
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		r := httptest.NewRequest(method, path, nil)
		r.Header.Set("Authorization", callerBearer)
		r.Header.Set("Cookie", "qits-session=secret")
		r = withRoles(r, who.roles...)
		rec := httptest.NewRecorder()
		err := c.Relay(rec, r, path, blobfs.WriteOptions{}, nil, nil)
		if err != nil {
			assertUntouched(t, rec)
		}
		check("Relay "+method, err)
	}
	return 5
}

// Every request carries the service's own bearer, whoever the caller is. The
// caller's credential never goes upstream.
func TestOwnBearerIsSentOnEveryMethod(t *testing.T) {
	for name, who := range map[string]Caller{
		"no roles":   {},
		"an agent":   {roles: []string{"qits:agent"}},
		"an admin":   {roles: []string{"qits:admin"}},
		"the system": Service(),
	} {
		t.Run(name, func(t *testing.T) {
			j := newSeenJava(t)
			store := newVolume(t)
			c := newClient(t, j.srv.URL, store)
			sent := each(t, c, who, testPath, func(what string, err error) {
				t.Helper()
				if err != nil {
					t.Errorf("%s: %v", what, err)
				}
			})
			j.onlyOwnBearer(t, sent)
			assertNothingStored(t, store)
		})
	}
}

// Without a bearer of its own the client sends nothing at all.
func TestNoRequestWithoutOwnBearer(t *testing.T) {
	for name, tokens := range map[string]TokenSource{
		"no token source":       nil,
		"the idp gives nothing": failingTokens{},
		"an empty token":        fixedToken(""),
	} {
		t.Run(name, func(t *testing.T) {
			j := newSeenJava(t)
			store := newVolume(t)
			c := newClient(t, j.srv.URL, store)
			c.Tokens = tokens
			for _, who := range []Caller{{}, {roles: []string{"qits:admin"}}, Service()} {
				for _, path := range []string{testPath, "/artifacts/api/things", "/v2/x/manifests/y"} {
					each(t, c, who, path, func(what string, err error) {
						t.Helper()
						if strings.HasPrefix(path, apiPrefix) && !who.service && len(who.roles) == 0 {
							// Refused earlier, by the role rule.
							if err == nil {
								t.Errorf("%s %s: no error", what, path)
							}
							return
						}
						if !errors.Is(err, ErrNoCredential) {
							t.Errorf("%s %s = %v; want ErrNoCredential", what, path, err)
						}
						if errors.Is(err, ErrNotFound) || errors.Is(err, ErrOff) || errors.Is(err, ErrUnreachable) {
							t.Errorf("%s %s: %v reads as a miss", what, path, err)
						}
					})
				}
			}
			if n := j.calls.Load(); n != 0 {
				t.Errorf("the Java service got %d requests, want 0", n)
			}
			assertNothingStored(t, store)
		})
	}
}

// A missing bearer is not "absent": a presence check must fail closed.
func TestExistsWithoutOwnBearerIsAnError(t *testing.T) {
	j := newSeenJava(t)
	c := newClient(t, j.srv.URL, nil)
	c.Tokens = nil
	ok, h, err := c.Exists(context.Background(), Service(), testPath)
	if ok || h != nil || !errors.Is(err, ErrNoCredential) {
		t.Errorf("Exists = %v, %v, %v; want false, nil, ErrNoCredential", ok, h, err)
	}
	// WriteError answers it as a failure of this service, not as a 404 or a 401.
	rec := httptest.NewRecorder()
	if got := WriteError(rec, err); got != http.StatusBadGateway {
		t.Errorf("WriteError = %d, want 502", got)
	}
	if n := j.calls.Load(); n != 0 {
		t.Errorf("the Java service got %d requests, want 0", n)
	}
}

// A cancelled ctx while the token is fetched is the ctx error, not a
// missing credential.
func TestTokenFetchCancelled(t *testing.T) {
	j := newSeenJava(t)
	c := newClient(t, j.srv.URL, nil)
	c.Tokens = failingTokens{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err := c.Exists(ctx, Service(), testPath)
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrNoCredential) {
		t.Errorf("Exists = %v; want context.Canceled only", err)
	}
	if n := j.calls.Load(); n != 0 {
		t.Errorf("the Java service got %d requests, want 0", n)
	}
}

// apiPaths are reads on which the Java service checks a role.
var apiPaths = []string{
	"/artifacts/api/things",
	"/artifacts/api/repositories/maven/packages?name=a%2Fb",
	"/artifacts/api/blobs/ci-baselines",
	"/artifacts/api/applications/qits-ci/versions",
}

// The own bearer passes every role check of the Java service. So a caller
// with no read role is refused here, and the Java service is not asked.
func TestReadWithoutARoleIsRefusedBeforeSending(t *testing.T) {
	for name, who := range map[string]Caller{
		"no roles":           {},
		"an empty role list": {roles: []string{}},
		"other roles":        {roles: []string{"qits:user", "qits:developer", "qits:ci"}},
		"a look-alike role":  {roles: []string{"qits:administrator", "QITS:ADMIN", "qits:admin ", "admin", "qits:system-x"}},
	} {
		t.Run(name, func(t *testing.T) {
			j := newSeenJava(t)
			store := newVolume(t)
			c := newClient(t, j.srv.URL, store)
			for _, path := range apiPaths {
				each(t, c, who, path, func(what string, err error) {
					t.Helper()
					var se *StatusError
					if !errors.As(err, &se) || se.Status != http.StatusForbidden {
						t.Errorf("%s %s = %v; want a *StatusError with 403", what, path, err)
						return
					}
					if se.Header == nil || len(se.Body) != 0 {
						t.Errorf("%s %s: header %v, body %q; want an empty header and no body", what, path, se.Header, se.Body)
					}
				})
			}
			if n := j.calls.Load(); n != 0 {
				t.Errorf("the Java service got %d requests, want 0", n)
			}
			// The refusal reaches the client as a 403.
			rec := httptest.NewRecorder()
			if got := WriteError(rec, &StatusError{Status: http.StatusForbidden, Header: http.Header{}}); got != http.StatusForbidden {
				t.Errorf("WriteError = %d, want 403", got)
			}
			assertNothingStored(t, store)
		})
	}
}

// Each of the four read roles, and the service's own work, may read the API.
func TestReadRolesPass(t *testing.T) {
	callers := map[string]Caller{"the service": Service()}
	for _, role := range []string{"qits:admin", "qits:agent", "qits:system", "qits:ci-run"} {
		callers[role] = Caller{roles: []string{role}}
		callers[role+" among others"] = Caller{roles: []string{"qits:user", role}}
	}
	for name, who := range callers {
		t.Run(name, func(t *testing.T) {
			j := newSeenJava(t)
			store := newVolume(t)
			c := newClient(t, j.srv.URL, store)
			sent := 0
			for _, path := range apiPaths {
				sent += each(t, c, who, path, func(what string, err error) {
					t.Helper()
					if err != nil {
						t.Errorf("%s %s: %v", what, path, err)
					}
				})
			}
			j.onlyOwnBearer(t, sent)
			assertNothingStored(t, store)
		})
	}
}

// A wire path needs only a valid credential at the Java service, and the
// gate has checked that: it is sent for a caller with no roles.
func TestWirePathsNeedNoRole(t *testing.T) {
	j := newSeenJava(t)
	store := newVolume(t)
	c := newClient(t, j.srv.URL, store)
	paths := []string{
		"/v2/x/manifests/y", "/v2/", "/artifacts/maven/maven/a/b/1.0/b-1.0.pom", "/artifacts/npm/npm/@qits%2Fui",
		"/artifacts/go/go/qits.wohlben.eu/x/@v/list", "/artifacts/docs/docs/site/1.0/index.html",
		// Near the API prefix, but not under it.
		"/artifacts/api", "/artifacts/apix/things", "/api/things", "/artifacts/maven/maven/artifacts/api/x",
	}
	sent := 0
	for _, path := range paths {
		sent += each(t, c, Caller{}, path, func(what string, err error) {
			t.Helper()
			if err != nil {
				t.Errorf("%s %s: %v", what, path, err)
			}
		})
	}
	j.onlyOwnBearer(t, sent)
	assertNothingStored(t, store)
}

// The garbage collection and the purge of the Java service are never asked,
// for any caller, as a read too.
func TestGCAndPurgeAreNeverSent(t *testing.T) {
	paths := []string{
		"/artifacts/api/gc", "/artifacts/api/gc/", "/artifacts/api/gc/runs", "/artifacts/api/gc/runs/7",
		"/artifacts/api/gc/sweep", "/artifacts/api/gc/pins/oci",
		"/artifacts/api/applications/qits-ci/purge", "/artifacts/api/applications/a%2Fb/purge",
		"/artifacts/api/applications/qits-ci/versions/1.0/purge",
	}
	callers := map[string]Caller{
		"no roles":    {},
		"an admin":    {roles: []string{"qits:admin"}},
		"the system":  {roles: []string{"qits:system"}},
		"every role":  {roles: []string{"qits:admin", "qits:agent", "qits:system", "qits:ci-run"}},
		"the service": Service(),
	}
	for name, who := range callers {
		t.Run(name, func(t *testing.T) {
			j := newSeenJava(t)
			store := newVolume(t)
			c := newClient(t, j.srv.URL, store)
			for _, path := range paths {
				for _, query := range []string{"", "?dryRun=true", "?x=/artifacts/maven/a", "?"} {
					each(t, c, who, path+query, func(what string, err error) {
						t.Helper()
						if !errors.Is(err, ErrNeverForwarded) {
							t.Errorf("%s %s = %v; want ErrNeverForwarded", what, path+query, err)
						}
						if err != nil && strings.Contains(err.Error(), "dryRun") {
							t.Errorf("%s: the error names the query: %v", what, err)
						}
					})
				}
			}
			if n := j.calls.Load(); n != 0 {
				t.Errorf("the Java service got %d requests, want 0", n)
			}
			assertNothingStored(t, store)
		})
	}
}

// A path that only names gc or purge elsewhere is an ordinary read.
func TestGCAndPurgeLookAlikesAreSent(t *testing.T) {
	j := newSeenJava(t)
	store := newVolume(t)
	c := newClient(t, j.srv.URL, store)
	paths := []string{
		"/artifacts/api/gcx", "/artifacts/api/things?next=/artifacts/api/gc/runs",
		"/artifacts/api/applications/qits-ci/purged", "/artifacts/api/applications/purge-me/versions",
		"/artifacts/maven/maven/gc/purge/1.0/purge", "/artifacts/api/repositories/gc/purge",
	}
	sent := 0
	for _, who := range []Caller{Service(), {roles: []string{"qits:agent"}}} {
		for _, path := range paths {
			sent += each(t, c, who, path, func(what string, err error) {
				t.Helper()
				if err != nil {
					t.Errorf("%s %s: %v", what, path, err)
				}
			})
		}
	}
	j.onlyOwnBearer(t, sent)
	assertNothingStored(t, store)
}

// --- miss, fetch, store ---

func TestFetchStagesAndCommits(t *testing.T) {
	content := pattern(300_000)
	var seen atomic.Value // http.Header
	var method, uri atomic.Value
	var bodyBytes atomic.Int64
	srv := java(t, func(w http.ResponseWriter, r *http.Request) {
		seen.Store(r.Header.Clone())
		method.Store(r.Method)
		uri.Store(r.RequestURI)
		n, _ := io.Copy(io.Discard, r.Body)
		bodyBytes.Store(n)
		w.Header().Set("Content-Type", "application/java-archive")
		w.Header().Set("ETag", `"abc"`)
		w.Header().Set("Last-Modified", "Mon, 07 Dec 2026 10:00:00 GMT")
		w.Write(content)
	})
	store := newVolume(t)
	c := newClient(t, srv.URL, store)

	const path = "/artifacts/maven/maven/a%20b/1.0/b-1.0.jar?x=1&y=%2F"
	got, err := c.Fetch(context.Background(), Service(), path,
		blobfs.WriteOptions{Hashes: []blobfs.Algorithm{blobfs.SHA1}})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	defer got.Temp.Discard()

	if got.Status != http.StatusOK {
		t.Errorf("Status = %d, want 200", got.Status)
	}
	if got.Temp.Size() != int64(len(content)) {
		t.Errorf("Size = %d, want %d", got.Temp.Size(), len(content))
	}
	if got.Temp.SHA256() != sha256Hex(content) {
		t.Errorf("SHA256 = %s, want %s", got.Temp.SHA256(), sha256Hex(content))
	}
	if got.Temp.Sum(blobfs.SHA1) != sha1Hex(content) {
		t.Errorf("SHA1 = %s, want %s", got.Temp.Sum(blobfs.SHA1), sha1Hex(content))
	}
	for name, want := range map[string]string{
		"Content-Type":  "application/java-archive",
		"ETag":          `"abc"`,
		"Last-Modified": "Mon, 07 Dec 2026 10:00:00 GMT",
	} {
		if got.Header.Get(name) != want {
			t.Errorf("header %s = %q, want %q", name, got.Header.Get(name), want)
		}
	}

	// What the Java service saw.
	if method.Load() != http.MethodGet {
		t.Errorf("method = %v, want GET", method.Load())
	}
	if uri.Load() != path {
		t.Errorf("request URI = %v, want %s", uri.Load(), path)
	}
	if bodyBytes.Load() != 0 {
		t.Errorf("the request carried a body of %d bytes", bodyBytes.Load())
	}
	h := seen.Load().(http.Header)
	want := map[string]string{
		"Authorization":   testBearer,
		"Accept-Encoding": "identity",
		"X-Qits-Caller":   "qits-artifacts-goservice",
		"Accept":          "*/*",
		"User-Agent":      "qits-artifacts-goservice",
	}
	for name, v := range want {
		if len(h[name]) != 1 || h[name][0] != v {
			t.Errorf("upstream header %s = %q, want %q", name, h[name], v)
		}
	}
	for name := range h {
		if _, ok := want[name]; !ok {
			t.Errorf("upstream request carried the extra header %s: %q", name, h[name])
		}
	}

	// Commit and read back.
	const rel = "maven/a/b/1.0/b-1.0.jar"
	if err := got.Temp.Commit(rel, blobfs.CreateOnly); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	stored, err := os.ReadFile(filepath.Join(store.Root(), filepath.FromSlash(rel)))
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if !bytes.Equal(stored, content) {
		t.Error("the stored file differs from what the Java service sent")
	}
	assertTmpEmpty(t, store)
}

func TestFetchEmptyBody(t *testing.T) {
	srv := java(t, func(w http.ResponseWriter, r *http.Request) { w.Header().Set("Content-Length", "0") })
	store := newVolume(t)
	got, err := newClient(t, srv.URL, store).Fetch(context.Background(), Caller{}, testPath, blobfs.WriteOptions{})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if got.Temp.Size() != 0 || got.Temp.SHA256() != sha256Hex(nil) {
		t.Errorf("empty body staged as %d bytes, sha256 %s", got.Temp.Size(), got.Temp.SHA256())
	}
	got.Temp.Discard()
	assertNothingStored(t, store)
}

func TestFetchWithoutStore(t *testing.T) {
	var calls atomic.Int32
	srv := java(t, func(http.ResponseWriter, *http.Request) { calls.Add(1) })
	c := newClient(t, srv.URL, nil)
	if _, err := c.Fetch(context.Background(), Caller{}, testPath, blobfs.WriteOptions{}); err == nil {
		t.Error("Fetch without a store: no error")
	}
	rec := httptest.NewRecorder()
	if err := c.Relay(rec, httptest.NewRequest(http.MethodGet, testPath, nil), testPath, blobfs.WriteOptions{}, nil, nil); err == nil {
		t.Error("Relay without a store: no error")
	}
	assertUntouched(t, rec)
	if calls.Load() != 0 {
		t.Errorf("the Java service got %d requests, want 0", calls.Load())
	}
}

func TestExists(t *testing.T) {
	var seen atomic.Value
	srv := java(t, func(w http.ResponseWriter, r *http.Request) {
		seen.Store(r.Method + " " + r.RequestURI + " " + r.Header.Get("Authorization") + " " + r.Header.Get("X-Qits-Caller"))
		w.Header().Set("ETag", `"e1"`)
		w.Header().Set("Content-Length", "42")
	})
	c := newClient(t, srv.URL, nil) // Exists needs no store
	ok, h, err := c.Exists(context.Background(), Service(), testPath+"?q=1")
	if !ok || err != nil {
		t.Fatalf("Exists = %v, %v; want true, nil", ok, err)
	}
	if h.Get("ETag") != `"e1"` || h.Get("Content-Length") != "42" {
		t.Errorf("headers = %v", h)
	}
	want := "HEAD " + testPath + "?q=1 " + testBearer + " qits-artifacts-goservice"
	if seen.Load() != want {
		t.Errorf("the Java service saw %q, want %q", seen.Load(), want)
	}
}

// --- relay ---

func TestRelayServesAndStores(t *testing.T) {
	content := pattern(700_000)
	var seen atomic.Value
	srv := java(t, func(w http.ResponseWriter, r *http.Request) {
		seen.Store(r.Header.Clone())
		h := w.Header()
		h.Set("Content-Type", "application/vnd.oci.image.layer.v1.tar+gzip")
		h.Set("Content-Length", strconv.Itoa(len(content)))
		h.Set("ETag", `"layer"`)
		h.Set("Last-Modified", "Mon, 07 Dec 2026 10:00:00 GMT")
		h.Set("Cache-Control", "max-age=31536000")
		h.Set("Docker-Content-Digest", "sha256:"+sha256Hex(content))
		h.Set("Docker-Distribution-Api-Version", "registry/2.0")
		h.Set("Content-Encoding", "identity")
		h.Set("X-Checksum-Sha1", sha1Hex(content))
		h.Set("X-Java-Internal", "not for the client")
		h.Set("Set-Cookie", "session=1")
		if r.Method == http.MethodGet {
			w.Write(content)
		}
	})
	store := newVolume(t)
	c := newClient(t, srv.URL, store)
	const rel = "oci/blobs/layer"

	var commits atomic.Int32
	handled := make(chan struct{}, 2)
	goService := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { handled <- struct{}{} }()
		err := c.Relay(w, r, r.URL.RequestURI(), blobfs.WriteOptions{Hashes: []blobfs.Algorithm{blobfs.SHA1}},
			[]string{"x-checksum-sha1", "X-Absent"},
			func(got *Fetched) error {
				commits.Add(1)
				if got.Status != http.StatusOK || got.Temp.Size() != int64(len(content)) ||
					got.Temp.SHA256() != sha256Hex(content) || got.Temp.Sum(blobfs.SHA1) != sha1Hex(content) {
					t.Errorf("commit got status %d, %d bytes, sha256 %s", got.Status, got.Temp.Size(), got.Temp.SHA256())
				}
				if got.Header.Get("ETag") != `"layer"` {
					t.Errorf("commit got ETag %q", got.Header.Get("ETag"))
				}
				f, err := got.Temp.Open()
				if err != nil {
					t.Errorf("open the staged file: %v", err)
					return err
				}
				staged, _ := io.ReadAll(f)
				f.Close()
				if !bytes.Equal(staged, content) {
					t.Error("the staged file differs")
				}
				return got.Temp.Commit(rel, blobfs.CreateOnly)
			})
		if err != nil {
			t.Errorf("Relay: %v", err)
		}
	}))
	defer goService.Close()

	request := func(method string) *http.Response {
		req, _ := http.NewRequest(method, goService.URL+testPath+"?a=b", nil)
		req.Header.Set("Authorization", callerBearer)
		req.Header.Set("Accept", "application/vnd.oci.image.layer.v1.tar+gzip")
		req.Header.Add("Accept", "application/octet-stream")
		req.Header.Set("Cookie", "session=secret")
		req.Header.Set("X-Custom", "caller header")
		req.Header.Set("Range", "bytes=0-9")
		req.Header.Set("If-None-Match", `"layer"`)
		req.Header.Set("X-Forwarded-For", "203.0.113.9")
		resp, err := goService.Client().Do(req)
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		return resp
	}
	checkHeaders := func(resp *http.Response) {
		t.Helper()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("status = %d, want 200", resp.StatusCode)
		}
		for name, want := range map[string]string{
			"Content-Type":                    "application/vnd.oci.image.layer.v1.tar+gzip",
			"Content-Length":                  strconv.Itoa(len(content)),
			"ETag":                            `"layer"`,
			"Last-Modified":                   "Mon, 07 Dec 2026 10:00:00 GMT",
			"Cache-Control":                   "max-age=31536000",
			"Docker-Content-Digest":           "sha256:" + sha256Hex(content),
			"Docker-Distribution-Api-Version": "registry/2.0",
			"Content-Encoding":                "identity",
			"X-Checksum-Sha1":                 sha1Hex(content),
			Header:                            "java",
		} {
			if got := resp.Header.Get(name); got != want {
				t.Errorf("client header %s = %q, want %q", name, got, want)
			}
		}
		for _, name := range []string{"X-Java-Internal", "Set-Cookie", "X-Absent"} {
			if v, ok := resp.Header[name]; ok {
				t.Errorf("client got the header %s: %q", name, v)
			}
		}
	}

	// HEAD first: headers only, nothing stored.
	resp := request(http.MethodHead)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	<-handled
	checkHeaders(resp)
	if len(body) != 0 {
		t.Errorf("HEAD got a body of %d bytes", len(body))
	}
	if commits.Load() != 0 {
		t.Errorf("HEAD called commit %d times", commits.Load())
	}
	assertNothingStored(t, store)

	// GET: the bytes, and the file on the volume.
	resp = request(http.MethodGet)
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("read the relayed body: %v", err)
	}
	checkHeaders(resp)
	// The client has its last byte before commit runs: wait for the handler.
	<-handled
	if !bytes.Equal(body, content) {
		t.Errorf("the client got %d bytes that differ from the %d sent", len(body), len(content))
	}
	if commits.Load() != 1 {
		t.Errorf("commit was called %d times, want 1", commits.Load())
	}
	stored, err := os.ReadFile(filepath.Join(store.Root(), filepath.FromSlash(rel)))
	if err != nil || !bytes.Equal(stored, content) {
		t.Errorf("the committed file is wrong: %v", err)
	}
	assertTmpEmpty(t, store)

	// What the Java service saw on the GET.
	h := seen.Load().(http.Header)
	if got := h.Values("Accept"); len(got) != 2 || got[0] != "application/vnd.oci.image.layer.v1.tar+gzip" || got[1] != "application/octet-stream" {
		t.Errorf("upstream Accept = %q", got)
	}
	// The own bearer, and not the caller's.
	if got := h.Values("Authorization"); len(got) != 1 || got[0] != testBearer {
		t.Errorf("upstream Authorization = %q, want only the own bearer", got)
	}
	if h.Get("Accept-Encoding") != "identity" || h.Get("X-Qits-Caller") != "qits-artifacts-goservice" {
		t.Errorf("upstream headers = %v", h)
	}
	for _, name := range []string{"Cookie", "X-Custom", "Range", "If-None-Match", "X-Forwarded-For"} {
		if v, ok := h[name]; ok {
			t.Errorf("the caller header %s went upstream: %q", name, v)
		}
	}
}

func TestRelayToRecorder(t *testing.T) {
	content := pattern(5000)
	srv := java(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Write(content)
	})
	store := newVolume(t)
	c := newClient(t, srv.URL, store)

	// A writer without deadlines works, and a nil commit only serves.
	rec := httptest.NewRecorder()
	if err := c.Relay(rec, httptest.NewRequest(http.MethodGet, testPath, nil), testPath, blobfs.WriteOptions{}, nil, nil); err != nil {
		t.Fatalf("Relay: %v", err)
	}
	if rec.Code != 200 || !bytes.Equal(rec.Body.Bytes(), content) || rec.Header().Get(Header) != "java" {
		t.Errorf("recorder: code %d, %d bytes, header %v", rec.Code, rec.Body.Len(), rec.Header())
	}
	assertNothingStored(t, store)

	// An error from commit comes back, after the client got its bytes.
	rec = httptest.NewRecorder()
	failed := errors.New("metadata write failed")
	err := c.Relay(rec, httptest.NewRequest(http.MethodGet, testPath, nil), testPath, blobfs.WriteOptions{}, nil,
		func(*Fetched) error { return failed })
	if !errors.Is(err, failed) || !errors.Is(err, ErrServed) {
		t.Errorf("Relay = %v, want ErrServed with the commit error", err)
	}
	if !bytes.Equal(rec.Body.Bytes(), content) {
		t.Error("the client did not get the whole body before the commit failed")
	}
	assertNothingStored(t, store)

	// Only GET and HEAD go upstream.
	rec = httptest.NewRecorder()
	if err := c.Relay(rec, httptest.NewRequest(http.MethodPut, testPath, nil), testPath, blobfs.WriteOptions{}, nil, nil); err == nil {
		t.Error("Relay of a PUT: no error")
	}
	assertUntouched(t, rec)
}

func TestRelayEmptyAndTinyBodies(t *testing.T) {
	for _, size := range []int{0, 1, 2} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			content := pattern(size)
			srv := java(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Length", strconv.Itoa(size))
				w.Write(content)
			})
			store := newVolume(t)
			var staged int64 = -1
			f := newFront(t, newClient(t, srv.URL, store), blobfs.WriteOptions{}, func(got *Fetched) error {
				staged = got.Temp.Size()
				return nil
			})
			resp, err := http.Get(f.srv.URL + testPath)
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil || !bytes.Equal(body, content) {
				t.Errorf("body = %v, %v; want %v", body, err, content)
			}
			if p := f.wait(t); p != nil {
				t.Errorf("the handler panicked: %v", p)
			}
			if f.commits.Load() != 1 || staged != int64(size) {
				t.Errorf("commits = %d, staged = %d", f.commits.Load(), staged)
			}
			assertNothingStored(t, store)
		})
	}
}

// --- a miss ---

func TestNotFoundIsAPlainMiss(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusGone} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			srv := java(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				io.WriteString(w, `{"message":"java says no"}`)
			})
			store := newVolume(t)
			c := newClient(t, srv.URL, store)

			ok, h, err := c.Exists(context.Background(), Caller{}, testPath)
			if ok || h != nil || err != nil {
				t.Errorf("Exists = %v, %v, %v; want false, nil, nil", ok, h, err)
			}
			got, err := c.Fetch(context.Background(), Caller{}, testPath, blobfs.WriteOptions{})
			if got != nil || !errors.Is(err, ErrNotFound) {
				t.Errorf("Fetch = %v, %v; want ErrNotFound", got, err)
			}
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				rec := httptest.NewRecorder()
				err = c.Relay(rec, httptest.NewRequest(method, testPath, nil), testPath, blobfs.WriteOptions{}, nil,
					func(*Fetched) error { t.Error("commit was called"); return nil })
				if !errors.Is(err, ErrNotFound) {
					t.Errorf("Relay %s = %v; want ErrNotFound", method, err)
				}
				assertUntouched(t, rec)
				// The family can still write its own 404.
				rec.WriteHeader(http.StatusNotFound)
				if rec.Code != http.StatusNotFound {
					t.Errorf("the family's own 404 came out as %d", rec.Code)
				}
			}
			assertNothingStored(t, store)
		})
	}
}

// --- other statuses ---

func TestStatusErrors(t *testing.T) {
	big := bytes.Repeat([]byte("E"), mib)
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusInternalServerError} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			srv := java(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Www-Authenticate", `Bearer realm="java"`)
				w.WriteHeader(status)
				w.Write(big)
			})
			store := newVolume(t)
			c := newClient(t, srv.URL, store)

			check := func(what string, err error, wantBody int) {
				t.Helper()
				var se *StatusError
				if !errors.As(err, &se) {
					t.Errorf("%s = %v; want a *StatusError", what, err)
					return
				}
				if se.Status != status {
					t.Errorf("%s: Status = %d, want %d", what, se.Status, status)
				}
				if len(se.Body) != wantBody {
					t.Errorf("%s: Body holds %d bytes, want %d", what, len(se.Body), wantBody)
				}
				if se.Header.Get("Www-Authenticate") == "" {
					t.Errorf("%s: the answer's headers are missing", what)
				}
				if want := fmt.Sprintf("upstream: the Java service answered %d", status); se.Error() != want {
					t.Errorf("%s: Error() = %q, want %q", what, se.Error(), want)
				}
				if errors.Is(err, ErrNotFound) || errors.Is(err, ErrUnreachable) || errors.Is(err, ErrBroken) {
					t.Errorf("%s: %v also matches another error kind", what, err)
				}
			}

			// Exists fails closed: an error, not "absent". A HEAD has no body.
			ok, h, err := c.Exists(context.Background(), Caller{}, testPath)
			if ok || h != nil {
				t.Errorf("Exists = %v, %v", ok, h)
			}
			check("Exists", err, 0)

			got, err := c.Fetch(context.Background(), Caller{}, testPath, blobfs.WriteOptions{})
			if got != nil {
				t.Error("Fetch returned a body")
			}
			check("Fetch", err, 64<<10)

			rec := httptest.NewRecorder()
			err = c.Relay(rec, httptest.NewRequest(http.MethodGet, testPath, nil), testPath, blobfs.WriteOptions{}, nil,
				func(*Fetched) error { t.Error("commit was called"); return nil })
			check("Relay", err, 64<<10)
			assertUntouched(t, rec)

			rec = httptest.NewRecorder()
			err = c.Relay(rec, httptest.NewRequest(http.MethodHead, testPath, nil), testPath, blobfs.WriteOptions{}, nil, nil)
			check("Relay HEAD", err, 0)
			assertUntouched(t, rec)

			assertNothingStored(t, store)
		})
	}
}

func TestOtherSuccessStatusOnGetIsAStatusError(t *testing.T) {
	srv := java(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	store := newVolume(t)
	_, err := newClient(t, srv.URL, store).Fetch(context.Background(), Caller{}, testPath, blobfs.WriteOptions{})
	var se *StatusError
	if !errors.As(err, &se) || se.Status != http.StatusNoContent {
		t.Errorf("Fetch = %v; want a *StatusError with 204", err)
	}
	assertNothingStored(t, store)
}

func TestRedirectIsNotFollowed(t *testing.T) {
	var targetCalls, calls atomic.Int32
	target := java(t, func(w http.ResponseWriter, r *http.Request) {
		targetCalls.Add(1)
		// The own bearer must not arrive at another host.
		if got := r.Header.Get("Authorization"); got != "" {
			t.Errorf("the redirect target got the credential %q", got)
		}
		io.WriteString(w, "from the redirect target")
	})
	srv := java(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if got := r.Header.Get("Authorization"); got != testBearer {
			t.Errorf("Authorization = %q, want the own bearer", got)
		}
		http.Redirect(w, r, target.URL+"/elsewhere", http.StatusFound)
	})
	store := newVolume(t)

	// The default client, and a caller's client that would follow redirects.
	for name, hc := range map[string]*http.Client{"default": nil, "custom": {}} {
		t.Run(name, func(t *testing.T) {
			c := newClient(t, srv.URL, store)
			c.HTTP = hc
			check := func(what string, err error) {
				t.Helper()
				var se *StatusError
				if !errors.As(err, &se) || se.Status != http.StatusFound {
					t.Errorf("%s = %v; want a *StatusError with 302", what, err)
					return
				}
				if se.Header.Get("Location") != target.URL+"/elsewhere" {
					t.Errorf("%s: Location = %q", what, se.Header.Get("Location"))
				}
			}
			_, _, err := c.Exists(context.Background(), Service(), testPath)
			check("Exists", err)
			_, err = c.Fetch(context.Background(), Service(), testPath, blobfs.WriteOptions{})
			check("Fetch", err)
			rec := httptest.NewRecorder()
			err = c.Relay(rec, httptest.NewRequest(http.MethodGet, testPath, nil), testPath, blobfs.WriteOptions{}, nil, nil)
			check("Relay", err)
			assertUntouched(t, rec)
		})
	}
	if targetCalls.Load() != 0 {
		t.Errorf("the redirect target was called %d times, want 0", targetCalls.Load())
	}
	// Two clients, each with Exists, Fetch and Relay.
	if calls.Load() != 6 {
		t.Errorf("the Java service got %d requests, want 6", calls.Load())
	}
	assertNothingStored(t, store)
}

// --- unreachable ---

func TestUnreachable(t *testing.T) {
	store := newVolume(t)
	c := newClient(t, closedOrigin(t), store)

	ok, h, err := c.Exists(context.Background(), Caller{}, testPath)
	if ok || h != nil || !errors.Is(err, ErrUnreachable) {
		t.Errorf("Exists = %v, %v, %v; want ErrUnreachable", ok, h, err)
	}
	got, err := c.Fetch(context.Background(), Caller{}, testPath, blobfs.WriteOptions{})
	if got != nil || !errors.Is(err, ErrUnreachable) {
		t.Errorf("Fetch = %v, %v; want ErrUnreachable", got, err)
	}
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		rec := httptest.NewRecorder()
		err = c.Relay(rec, httptest.NewRequest(method, testPath, nil), testPath, blobfs.WriteOptions{}, nil,
			func(*Fetched) error { t.Error("commit was called"); return nil })
		if !errors.Is(err, ErrUnreachable) {
			t.Errorf("Relay %s = %v; want ErrUnreachable", method, err)
		}
		assertUntouched(t, rec)
	}
	assertNothingStored(t, store)
}

func TestNoHeadersWithinStallTimeoutIsUnreachable(t *testing.T) {
	stop := make(chan struct{})
	srv := java(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-stop:
		}
	})
	t.Cleanup(func() { close(stop) })
	store := newVolume(t)
	c := newClient(t, srv.URL, store)
	c.StallTimeout = 200 * time.Millisecond

	start := time.Now()
	_, _, err := c.Exists(context.Background(), Caller{}, testPath)
	if !errors.Is(err, ErrUnreachable) {
		t.Errorf("Exists = %v; want ErrUnreachable", err)
	}
	_, err = c.Fetch(context.Background(), Caller{}, testPath, blobfs.WriteOptions{})
	if !errors.Is(err, ErrUnreachable) {
		t.Errorf("Fetch = %v; want ErrUnreachable", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("two stalled requests took %s", took)
	}
	assertNothingStored(t, store)
}

// --- partial failure leaves nothing ---

func TestPartialBodyLeavesNothing(t *testing.T) {
	half := pattern(mib / 2)
	framings := map[string]struct {
		framing string
		part    []byte
	}{
		// Content-Length says 1 MiB, half arrives.
		"content-length": {"Content-Length: " + strconv.Itoa(mib), half},
		// A chunked body that stops inside a chunk and never ends.
		"chunked": {"Transfer-Encoding: chunked", append([]byte(fmt.Sprintf("%x\r\n", mib)), half...)},
	}
	for name, tc := range framings {
		t.Run(name, func(t *testing.T) {
			srv := java(t, func(w http.ResponseWriter, r *http.Request) { sendPartial(t, w, tc.framing, tc.part) })
			store := newVolume(t)
			c := newClient(t, srv.URL, store)

			got, err := c.Fetch(context.Background(), Caller{}, testPath, blobfs.WriteOptions{})
			if got != nil || !errors.Is(err, ErrBroken) {
				t.Fatalf("Fetch = %v, %v; want ErrBroken", got, err)
			}
			assertNothingStored(t, store)

			// The same through a real server: the "Go service" relays.
			f := newFront(t, c, blobfs.WriteOptions{}, func(got *Fetched) error {
				return got.Temp.Commit("must/not/exist", blobfs.CreateOnly)
			})
			resp, err := http.Get(f.srv.URL + testPath)
			if err != nil {
				t.Fatalf("GET through the Go service: %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Errorf("status = %d, want the 200 that was already sent", resp.StatusCode)
			}
			body, err := io.ReadAll(resp.Body)
			if err == nil {
				t.Errorf("the client read %d bytes and a clean end; want a failed transfer", len(body))
			}
			if len(body) >= mib {
				t.Errorf("the client got %d bytes of a body that was cut at %d", len(body), len(half))
			}
			if p := f.wait(t); p != http.ErrAbortHandler {
				t.Errorf("the handler ended with %v; want panic(http.ErrAbortHandler)", p)
			}
			if f.commits.Load() != 0 {
				t.Errorf("commit was called %d times", f.commits.Load())
			}
			assertNothingStored(t, store)
		})
	}
}

// A body that is shorter than its Content-Length says, on a connection that
// stays open, must not pass either. The Go client reports it as an early end.
func TestShortBodyAgainstContentLength(t *testing.T) {
	srv := java(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1000")
		w.Write(pattern(400))
		// The server cuts the connection when the handler wrote too little.
	})
	store := newVolume(t)
	got, err := newClient(t, srv.URL, store).Fetch(context.Background(), Caller{}, testPath, blobfs.WriteOptions{})
	if got != nil || !errors.Is(err, ErrBroken) {
		t.Errorf("Fetch = %v, %v; want ErrBroken", got, err)
	}
	assertNothingStored(t, store)
}

// The count check itself, with a body that ends cleanly but too early.
func TestCheckLengthComparesCounts(t *testing.T) {
	a := &answer{resp: &http.Response{ContentLength: 10}, body: &stalledBody{n: 9}}
	if err := a.checkLength(); !errors.Is(err, ErrBroken) {
		t.Errorf("9 of 10 bytes: %v; want ErrBroken", err)
	}
	a.body.n = 10
	if err := a.checkLength(); err != nil {
		t.Errorf("10 of 10 bytes: %v", err)
	}
	a.resp.ContentLength = -1
	if err := a.checkLength(); err != nil {
		t.Errorf("no Content-Length: %v", err)
	}
}

// --- stall ---

func TestStalledBody(t *testing.T) {
	half := pattern(mib / 2)
	stop := make(chan struct{})
	srv := java(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(mib))
		w.Write(half)
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-stop:
		}
	})
	t.Cleanup(func() { close(stop) })
	store := newVolume(t)
	c := newClient(t, srv.URL, store)
	c.StallTimeout = 200 * time.Millisecond

	start := time.Now()
	got, err := c.Fetch(context.Background(), Caller{}, testPath, blobfs.WriteOptions{})
	took := time.Since(start)
	if got != nil || !errors.Is(err, ErrBroken) {
		t.Errorf("Fetch = %v, %v; want ErrBroken", got, err)
	}
	if took < 150*time.Millisecond || took > 3*time.Second {
		t.Errorf("Fetch gave up after %s; want about 200ms", took)
	}
	assertNothingStored(t, store)

	// Relay: the client sees a failed transfer.
	f := newFront(t, c, blobfs.WriteOptions{}, nil)
	resp, err := http.Get(f.srv.URL + testPath)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if _, err := io.ReadAll(resp.Body); err == nil {
		t.Error("the client read a clean end of a stalled body")
	}
	if p := f.wait(t); p != http.ErrAbortHandler {
		t.Errorf("the handler ended with %v; want panic(http.ErrAbortHandler)", p)
	}
	if f.commits.Load() != 0 {
		t.Errorf("commit was called %d times", f.commits.Load())
	}
	assertNothingStored(t, store)
}

// A slow body that keeps sending is not a stall.
func TestSlowBodyIsNotAStall(t *testing.T) {
	content := pattern(10)
	srv := java(t, func(w http.ResponseWriter, r *http.Request) {
		for _, b := range content {
			w.Write([]byte{b})
			w.(http.Flusher).Flush()
			time.Sleep(60 * time.Millisecond)
		}
	})
	store := newVolume(t)
	c := newClient(t, srv.URL, store)
	c.StallTimeout = 400 * time.Millisecond // less than the whole transfer
	got, err := c.Fetch(context.Background(), Caller{}, testPath, blobfs.WriteOptions{})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if got.Temp.SHA256() != sha256Hex(content) {
		t.Error("the staged bytes differ")
	}
	got.Temp.Discard()
	assertNothingStored(t, store)
}

// --- cancellation ---

// slowJava sends a large body in small steps until the caller goes away.
func slowJava(t *testing.T, total int) *httptest.Server {
	chunk := pattern(32 << 10)
	return java(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(total))
		for sent := 0; sent < total; sent += len(chunk) {
			if _, err := w.Write(chunk); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
	})
}

func TestFetchCancelledLeavesNothing(t *testing.T) {
	srv := slowJava(t, 64*mib)
	store := newVolume(t)
	c := newClient(t, srv.URL, store)

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(150*time.Millisecond, cancel)
	start := time.Now()
	got, err := c.Fetch(ctx, Caller{}, testPath, blobfs.WriteOptions{})
	if got != nil || !errors.Is(err, context.Canceled) {
		t.Errorf("Fetch = %v, %v; want context.Canceled", got, err)
	}
	if errors.Is(err, ErrBroken) || errors.Is(err, ErrUnreachable) {
		t.Errorf("a cancelled Fetch blames the Java service: %v", err)
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("a cancelled Fetch took %s", took)
	}
	assertNothingStored(t, store)

	// Cancelled before the request: no call, the ctx error.
	_, err = c.Fetch(ctx, Caller{}, testPath, blobfs.WriteOptions{})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("Fetch with a dead ctx = %v", err)
	}
	_, _, err = c.Exists(ctx, Caller{}, testPath)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("Exists with a dead ctx = %v", err)
	}
	assertNothingStored(t, store)
}

func TestClientGoesAwayMidRelay(t *testing.T) {
	srv := slowJava(t, 64*mib)
	store := newVolume(t)
	c := newClient(t, srv.URL, store)
	f := newFront(t, c, blobfs.WriteOptions{}, func(got *Fetched) error {
		return got.Temp.Commit("must/not/exist", blobfs.CreateOnly)
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, f.srv.URL+testPath, nil)
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	first := make([]byte, 4096)
	if _, err := io.ReadFull(resp.Body, first); err != nil {
		t.Fatalf("read the first bytes: %v", err)
	}
	if !bytes.Equal(first, pattern(32 << 10)[:4096]) {
		t.Error("the first bytes differ")
	}

	gone := time.Now()
	cancel()
	if p := f.wait(t); p != http.ErrAbortHandler {
		t.Errorf("the handler ended with %v; want panic(http.ErrAbortHandler)", p)
	}
	// 64 MiB at this pace would take about 10 s: the handler must not finish
	// the copy for a client that is gone.
	if took := time.Since(gone); took > 3*time.Second {
		t.Errorf("the handler returned %s after the client went away", took)
	}
	if f.commits.Load() != 0 {
		t.Errorf("commit was called %d times", f.commits.Load())
	}
	assertNothingStored(t, store)
}

// failingWriter is a client whose connection breaks after some bytes.
type failingWriter struct {
	header  http.Header
	written int
	limit   int
}

func (w *failingWriter) Header() http.Header { return w.header }
func (w *failingWriter) WriteHeader(int)     {}
func (w *failingWriter) Write(p []byte) (int, error) {
	if w.written+len(p) > w.limit {
		return 0, errors.New("broken pipe")
	}
	w.written += len(p)
	return len(p), nil
}

// A failed write to the client stops the copy at once, also while the Java
// service still sends.
func TestClientWriteFailureStopsTheCopy(t *testing.T) {
	var sent atomic.Int64
	chunk := pattern(32 << 10)
	srv := java(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(64*mib))
		for i := 0; i < 64*mib/len(chunk); i++ {
			if _, err := w.Write(chunk); err != nil {
				return
			}
			sent.Add(int64(len(chunk)))
		}
	})
	store := newVolume(t)
	c := newClient(t, srv.URL, store)

	w := &failingWriter{header: http.Header{}, limit: 100_000}
	var panicked any
	func() {
		defer func() { panicked = recover() }()
		c.Relay(w, httptest.NewRequest(http.MethodGet, testPath, nil), testPath, blobfs.WriteOptions{}, nil,
			func(*Fetched) error { t.Error("commit was called"); return nil })
	}()
	if panicked != http.ErrAbortHandler {
		t.Errorf("Relay ended with %v; want panic(http.ErrAbortHandler)", panicked)
	}
	if w.written > w.limit {
		t.Errorf("wrote %d bytes to a client that broke at %d", w.written, w.limit)
	}
	assertNothingStored(t, store)
}

// --- the caller's checks ---

func TestMaxBytes(t *testing.T) {
	content := pattern(200_000)
	handlers := map[string]http.HandlerFunc{
		// With a Content-Length the answer is refused before its body.
		"content-length": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", strconv.Itoa(len(content)))
			w.Write(content)
		},
		// Without one the cap is found while staging.
		"chunked": func(w http.ResponseWriter, r *http.Request) {
			w.Write(content[:1000])
			w.(http.Flusher).Flush()
			w.Write(content[1000:])
		},
	}
	for name, h := range handlers {
		t.Run(name, func(t *testing.T) {
			srv := java(t, h)
			store := newVolume(t)
			c := newClient(t, srv.URL, store)
			o := blobfs.WriteOptions{MaxBytes: 100_000}

			got, err := c.Fetch(context.Background(), Caller{}, testPath, o)
			var tooLarge *blobfs.TooLargeError
			if got != nil || !errors.As(err, &tooLarge) || tooLarge.Limit != 100_000 {
				t.Errorf("Fetch = %v, %v; want a *blobfs.TooLargeError with the limit", got, err)
			}
			assertNothingStored(t, store)

			f := newFront(t, c, o, nil)
			resp, err := http.Get(f.srv.URL + testPath)
			if err != nil {
				t.Fatal(err)
			}
			body, readErr := io.ReadAll(resp.Body)
			resp.Body.Close()
			p := f.wait(t)
			if name == "content-length" {
				// Refused before a byte: the family answers in its own shape.
				relayErr, _ := f.err.Load().(error)
				if p != nil || !errors.As(relayErr, &tooLarge) {
					t.Errorf("Relay = %v (panic %v); want a *blobfs.TooLargeError", relayErr, p)
				}
			} else if p != http.ErrAbortHandler || readErr == nil {
				t.Errorf("handler ended with %v, client read %d bytes with error %v; want an aborted transfer", p, len(body), readErr)
			}
			if f.commits.Load() != 0 {
				t.Errorf("commit was called %d times", f.commits.Load())
			}
			assertNothingStored(t, store)
		})
	}

	// A body of exactly MaxBytes passes.
	srv := java(t, handlers["chunked"])
	store := newVolume(t)
	got, err := newClient(t, srv.URL, store).Fetch(context.Background(), Caller{}, testPath, blobfs.WriteOptions{MaxBytes: int64(len(content))})
	if err != nil {
		t.Fatalf("Fetch at the cap: %v", err)
	}
	got.Temp.Discard()
	assertNothingStored(t, store)
}

func TestDigestMismatch(t *testing.T) {
	content := pattern(100_000)
	srv := java(t, func(w http.ResponseWriter, r *http.Request) { w.Write(content) })
	store := newVolume(t)
	c := newClient(t, srv.URL, store)
	wrong := blobfs.WriteOptions{SHA256: sha256Hex([]byte("something else"))}

	got, err := c.Fetch(context.Background(), Caller{}, testPath, wrong)
	if got != nil || !errors.Is(err, ErrBroken) || !errors.Is(err, blobfs.ErrDigestMismatch) {
		t.Errorf("Fetch = %v, %v; want ErrBroken and blobfs.ErrDigestMismatch", got, err)
	}
	assertNothingStored(t, store)

	// Relay: the whole body arrived, but it is the wrong one. The client
	// must not get a body that looks complete.
	f := newFront(t, c, wrong, nil)
	resp, err := http.Get(f.srv.URL + testPath)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err == nil || len(body) >= len(content) {
		t.Errorf("the client read %d of %d bytes with error %v; want a failed transfer", len(body), len(content), err)
	}
	if p := f.wait(t); p != http.ErrAbortHandler {
		t.Errorf("the handler ended with %v; want panic(http.ErrAbortHandler)", p)
	}
	if f.commits.Load() != 0 {
		t.Errorf("commit was called %d times", f.commits.Load())
	}
	assertNothingStored(t, store)

	// The right digest passes, in upper case too.
	right := blobfs.WriteOptions{SHA256: sha256Hex(content)}
	ok, err := c.Fetch(context.Background(), Caller{}, testPath, right)
	if err != nil {
		t.Fatalf("Fetch with the right digest: %v", err)
	}
	ok.Temp.Discard()

	// A wrong expected size is a broken body as well.
	got, err = c.Fetch(context.Background(), Caller{}, testPath, blobfs.WriteOptions{Size: 5})
	if got != nil || !errors.Is(err, ErrBroken) || !errors.Is(err, blobfs.ErrSizeMismatch) {
		t.Errorf("Fetch = %v, %v; want ErrBroken and blobfs.ErrSizeMismatch", got, err)
	}
	assertNothingStored(t, store)
}

// --- concurrent identical misses ---

func TestConcurrentIdenticalMisses(t *testing.T) {
	content := pattern(2 * mib)
	var requests atomic.Int32
	srv := java(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Write(content)
	})
	store := newVolume(t)
	c := newClient(t, srv.URL, store)
	const rel = "maven/a/b/1.0/b-1.0.jar"
	const n = 16

	results := make([]error, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			got, err := c.Fetch(context.Background(), Service(), testPath, blobfs.WriteOptions{})
			if err != nil {
				results[i] = fmt.Errorf("fetch: %w", err)
				return
			}
			defer got.Temp.Discard()
			if got.Temp.SHA256() != sha256Hex(content) {
				results[i] = errors.New("staged bytes differ")
				return
			}
			results[i] = got.Temp.Commit(rel, blobfs.CreateOnly)
		}()
	}
	close(start)
	wg.Wait()

	won, lost := 0, 0
	for i, err := range results {
		switch {
		case err == nil:
			won++
		case errors.Is(err, blobfs.ErrExists):
			lost++
		default:
			t.Errorf("goroutine %d: %v", i, err)
		}
	}
	if won != 1 || lost != n-1 {
		t.Errorf("%d commits won and %d found the file; want 1 and %d", won, lost, n-1)
	}
	if requests.Load() != n {
		t.Errorf("the Java service got %d requests, want %d", requests.Load(), n)
	}
	sum, err := store.SHA256Of(context.Background(), rel)
	if err != nil || sum != sha256Hex(content) {
		t.Errorf("the stored file: sha256 %s, %v", sum, err)
	}
	files, size, _ := store.TreeSize("")
	if files != 1 || size != int64(len(content)) {
		t.Errorf("the volume holds %d files with %d bytes", files, size)
	}
	assertTmpEmpty(t, store)
}

// --- bounded memory ---

func TestRelayMemoryIsBounded(t *testing.T) {
	const (
		total     = 256 * mib
		blockSize = 64 << 10
		allowed   = 32 * mib
	)
	// The fake Java service makes the body block by block: it is never in
	// memory as a whole. It reports the digest of what it sent.
	sentSum := make(chan string, 1)
	srv := java(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(total))
		block := pattern(blockSize)
		h := sha256.New()
		for i := range total / blockSize {
			binary.BigEndian.PutUint64(block, uint64(i))
			h.Write(block)
			if _, err := w.Write(block); err != nil {
				t.Errorf("the generator could not write block %d: %v", i, err)
				break
			}
		}
		sentSum <- hex.EncodeToString(h.Sum(nil))
	})
	store := newVolume(t)
	c := newClient(t, srv.URL, store)

	var stagedSize int64
	var stagedSum string
	var stagedFileSize int64
	f := newFront(t, c, blobfs.WriteOptions{MaxBytes: total}, func(got *Fetched) error {
		stagedSize, stagedSum = got.Temp.Size(), got.Temp.SHA256()
		file, err := got.Temp.Open()
		if err != nil {
			return err
		}
		defer file.Close()
		st, err := file.Stat()
		if err != nil {
			return err
		}
		stagedFileSize = st.Size()
		// No Commit: Relay discards the 256 MiB right after this returns.
		return nil
	})

	heap := func() int64 {
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return int64(m.HeapAlloc)
	}
	runtime.GC()
	before := heap()

	// Sample the heap during the transfer.
	var peak atomic.Int64
	peak.Store(before)
	stopSampling, sampled := make(chan struct{}), make(chan struct{})
	samples := 0
	go func() {
		defer close(sampled)
		tick := time.NewTicker(20 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stopSampling:
				return
			case <-tick.C:
				samples++
				if h := heap(); h > peak.Load() {
					peak.Store(h)
				}
			}
		}
	}()

	resp, err := http.Get(f.srv.URL + testPath)
	if err != nil {
		t.Fatal(err)
	}
	clientHash := sha256.New()
	received, err := io.Copy(clientHash, resp.Body) // hashes and drops the body
	resp.Body.Close()
	if err != nil {
		t.Fatalf("read the relayed body: %v", err)
	}
	if p := f.wait(t); p != nil {
		t.Fatalf("the handler panicked: %v", p)
	}
	close(stopSampling)
	<-sampled
	runtime.GC()
	after := heap()

	want := <-sentSum
	if received != total || hex.EncodeToString(clientHash.Sum(nil)) != want {
		t.Errorf("the client got %d bytes with a digest that differs; want %d", received, total)
	}
	if f.commits.Load() != 1 {
		t.Fatalf("commit was called %d times, want 1", f.commits.Load())
	}
	if stagedSize != total || stagedFileSize != total {
		t.Errorf("staged %d bytes, the file holds %d; want %d", stagedSize, stagedFileSize, total)
	}
	if stagedSum != want {
		t.Errorf("staged sha256 = %s, want %s", stagedSum, want)
	}
	if samples < 3 {
		t.Errorf("only %d heap samples during the transfer", samples)
	}
	t.Logf("heap: before %d KiB, peak %d KiB (%d samples), after %d KiB",
		before>>10, peak.Load()>>10, samples, after>>10)
	if grew := peak.Load() - before; grew > allowed {
		t.Errorf("the heap grew by %d MiB during the transfer; want at most %d MiB", grew/mib, allowed/mib)
	}
	if grew := after - before; grew > allowed {
		t.Errorf("the heap grew by %d MiB after the transfer; want at most %d MiB", grew/mib, allowed/mib)
	}
	assertNothingStored(t, store)
}

// --- WriteError ---

func TestWriteError(t *testing.T) {
	javaBody := []byte("java stack trace: secret")
	cases := []struct {
		name string
		err  error
		want int
	}{
		{"not found", ErrNotFound, 404},
		{"wrapped not found", fmt.Errorf("maven: %w", ErrNotFound), 404},
		{"401", &StatusError{Status: 401, Body: javaBody}, 401},
		{"403", fmt.Errorf("oci: %w", &StatusError{Status: 403, Body: javaBody}), 403},
		{"500", &StatusError{Status: 500, Body: javaBody}, 502},
		{"503", &StatusError{Status: 503, Body: javaBody}, 502},
		{"302", &StatusError{Status: 302, Body: javaBody}, 502},
		{"400", &StatusError{Status: 400, Body: javaBody}, 502},
		{"unreachable", fmt.Errorf("%w: dial tcp 10.0.0.1:8080: connection refused", ErrUnreachable), 502},
		{"broken", ErrBroken, 502},
		{"digest", fmt.Errorf("%w: %w", ErrBroken, blobfs.ErrDigestMismatch), 502},
		{"off", ErrOff, 404},
		{"too large", &blobfs.TooLargeError{Limit: 1}, 502},
		{"cancelled", context.Canceled, 502},
		{"other", errors.New("disk failed at /data/secret"), 502},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			if got := WriteError(rec, tc.err); got != tc.want {
				t.Errorf("WriteError returned %d, want %d", got, tc.want)
			}
			if rec.Code != tc.want {
				t.Errorf("wrote status %d, want %d", rec.Code, tc.want)
			}
			if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
				t.Errorf("Content-Type = %q", ct)
			}
			var body map[string]string
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("body %q is not JSON: %v", rec.Body.String(), err)
			}
			if len(body) != 1 || body["message"] == "" {
				t.Errorf("body = %v; want only a message", body)
			}
			for _, leak := range []string{"secret", "10.0.0.1", "stack trace"} {
				if bytes.Contains(rec.Body.Bytes(), []byte(leak)) {
					t.Errorf("the body leaks %q: %s", leak, rec.Body.String())
				}
			}
			if rec.Header().Get(Header) != "" {
				t.Errorf("an error answer carries %s", Header)
			}
		})
	}
}

// --- GetJSON ---

func TestGetJSON(t *testing.T) {
	type doc struct {
		Names []string `json:"names"`
	}
	const path = "/artifacts/api/things?name=a%2Fb"
	var asked atomic.Int32
	srv := java(t, func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		if r.Method != http.MethodGet || r.URL.RequestURI() != path {
			t.Errorf("the Java service got %s %s", r.Method, r.URL.RequestURI())
		}
		if got := r.Header.Get("Authorization"); got != testBearer {
			t.Errorf("Authorization = %q", got)
		}
		if got := r.Header.Get("Accept"); got != "application/json" {
			t.Errorf("Accept = %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"names":["a","b"],"more":1}`)
	})
	// No store: GetJSON stages nothing.
	c := newClient(t, srv.URL, nil)
	var got doc
	if err := c.GetJSON(context.Background(), Service(), path, 0, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Names) != 2 || got.Names[0] != "a" || got.Names[1] != "b" || asked.Load() != 1 {
		t.Errorf("got %+v after %d calls", got, asked.Load())
	}
}

func TestGetJSONOff(t *testing.T) {
	var nilClient *Client
	for name, c := range map[string]*Client{"nil": nilClient, "zero": {}} {
		var v map[string]any
		if err := c.GetJSON(context.Background(), Caller{}, testPath, 0, &v); !errors.Is(err, ErrOff) || v != nil {
			t.Errorf("%s: GetJSON = %v, %v; want ErrOff and nothing decoded", name, err, v)
		}
	}
}

func TestGetJSONFailures(t *testing.T) {
	body := func(status int, text string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
			io.WriteString(w, text)
		}
	}
	chunked := func(text string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.(http.Flusher).Flush() // no Content-Length
			io.WriteString(w, text)
		}
	}
	var tooLarge *blobfs.TooLargeError
	var status *StatusError
	for _, c := range []struct {
		name  string
		h     http.HandlerFunc
		check func(error) bool
	}{
		{"404 is a plain miss", body(404, "no"), func(err error) bool { return errors.Is(err, ErrNotFound) }},
		{"500 is a status error", body(500, "boom"), func(err error) bool { return errors.As(err, &status) && status.Status == 500 }},
		{"204 is not success", body(204, ""), func(err error) bool { return errors.As(err, &status) && status.Status == 204 }},
		{"not JSON is broken", body(200, "<html>"), func(err error) bool { return errors.Is(err, ErrBroken) }},
		{"the wrong JSON is broken", body(200, `{"names":"one"}`), func(err error) bool { return errors.Is(err, ErrBroken) }},
		{"a declared length over the cap", body(200, `{"names":["0123456789"]}`), func(err error) bool { return errors.As(err, &tooLarge) && tooLarge.Limit == 16 }},
		{"a chunked body over the cap", chunked(`{"names":["0123456789"]}`), func(err error) bool { return errors.As(err, &tooLarge) && tooLarge.Limit == 16 }},
		{"a body that ends early", func(w http.ResponseWriter, r *http.Request) { sendPartial(t, w, "Content-Length: 10", []byte(`{"na`)) },
			func(err error) bool { return errors.Is(err, ErrBroken) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			client := newClient(t, java(t, c.h).URL, nil)
			var got struct {
				Names []string `json:"names"`
			}
			err := client.GetJSON(context.Background(), Caller{}, testPath, 16, &got)
			if err == nil || !c.check(err) {
				t.Errorf("GetJSON = %v", err)
			}
		})
	}
	t.Run("unreachable", func(t *testing.T) {
		var v any
		err := newClient(t, closedOrigin(t), nil).GetJSON(context.Background(), Caller{}, testPath, 0, &v)
		if !errors.Is(err, ErrUnreachable) {
			t.Errorf("GetJSON = %v; want ErrUnreachable", err)
		}
	})
}

func TestPostJSON(t *testing.T) {
	const path = "/artifacts/api/migration/forget"
	srv := java(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Method != http.MethodPost || r.URL.RequestURI() != path || string(body) != `{"items":["a"]}` {
			t.Errorf("the Java service got %s %s %s", r.Method, r.URL.RequestURI(), body)
		}
		if r.Header.Get("Authorization") != testBearer || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("headers: %v", r.Header)
		}
		io.WriteString(w, `{"forgotten":["a"]}`)
	})
	c := newClient(t, srv.URL, nil)
	var got struct {
		Forgotten []string `json:"forgotten"`
	}
	if err := c.PostJSON(context.Background(), Service(), path, map[string][]string{"items": {"a"}}, 0, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Forgotten) != 1 || got.Forgotten[0] != "a" {
		t.Errorf("got %+v", got)
	}
	// Only this service's own work may write to the Java service.
	var status *StatusError
	admin := Caller{roles: []string{"qits:admin"}}
	if err := c.PostJSON(context.Background(), admin, path, map[string][]string{"items": {"a"}}, 0, &got); !errors.As(err, &status) || status.Status != http.StatusForbidden {
		t.Errorf("a caller's write: %v", err)
	}
	var nilClient *Client
	if err := nilClient.PostJSON(context.Background(), Service(), path, nil, 0, &got); !errors.Is(err, ErrOff) {
		t.Errorf("off: %v", err)
	}
}
