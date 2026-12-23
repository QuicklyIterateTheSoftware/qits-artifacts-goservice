package gomod_test

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/config"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gomod"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

func TestGoProxyDocsFilesSumdbAndInternalPrefix(t *testing.T) {
	var upstreamHits, sumdbHits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		switch r.URL.Path {
		case "/github.com/!azure/pkg/@v/list":
			if r.Header.Get("If-None-Match") == `"l1"` {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", `"l1"`)
			_, _ = w.Write([]byte("v1.0.0\n"))
		case "/github.com/!azure/pkg/@latest":
			_, _ = w.Write([]byte(`{"Version":"v1.0.0","Time":"2026-01-01T00:00:00Z"}`))
		case "/github.com/!azure/pkg/@v/main.info":
			_, _ = w.Write([]byte(`{"Version":"v1.0.1-0.20261218-abcdef","Time":"2026-12-18T00:00:00Z"}`))
		case "/github.com/!azure/pkg/@v/v1.0.0.info":
			_, _ = w.Write([]byte(`{"Version":"v1.0.0","Time":"2026-01-01T00:00:00Z"}`))
		case "/github.com/!azure/pkg/@v/v1.0.0.mod":
			_, _ = w.Write([]byte("module github.com/Azure/pkg\n"))
		case "/github.com/!azure/pkg/@v/v1.0.0.zip":
			_, _ = w.Write([]byte("zip-bytes"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	sumdb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sumdbHits.Add(1)
		if r.URL.Path == "/latest" {
			_, _ = w.Write([]byte("go.sum database tree\n1\n"))
			return
		}
		if r.URL.Path == "/lookup/github.com/!azure/pkg@v1.0.0" {
			_, _ = w.Write([]byte("1\n"))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer sumdb.Close()

	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	env := testkit.Start(t, testkit.Options{
		Families: []app.Family{repositories.Family(), gomod.Family()},
		Now:      func() time.Time { return now },
		Config: func(c *config.Config) {
			c.Mirror.GoUpstream = upstream.URL
			c.Mirror.GoSumdbUpstream = sumdb.URL
			c.Mirror.GoDocumentTTL = 10 * time.Minute
		},
	})
	agent := env.Idp.Agent(t)
	ci := env.Idp.CIRun(t)

	// Internal module prefix qits.localhost must return 404 without hitting upstream.
	ri, _ := env.Request(t, "GET", "/artifacts/go/golang/qits."+testkit.Domain+"/lib/@v/list", agent, "")
	if ri.StatusCode != http.StatusNotFound || upstreamHits.Load() != 0 {
		t.Fatalf("internal prefix leaked or wrong status: %d hits=%d", ri.StatusCode, upstreamHits.Load())
	}
	// Removed /mirror/go/ cutover alias returns 404 without hitting upstream.
	r404Alias, _ := env.Request(t, "GET", "/mirror/go/golang/github.com/!azure/pkg/@v/list", agent, "")
	if r404Alias.StatusCode != http.StatusNotFound || upstreamHits.Load() != 0 {
		t.Fatalf("removed mirror go alias: status=%d hits=%d", r404Alias.StatusCode, upstreamHits.Load())
	}

	// List & latest caching + TTL revalidation.
	rl1, bl1 := env.Request(t, "GET", "/artifacts/go/golang/github.com/!azure/pkg/@v/list", agent, "")
	if rl1.StatusCode != 200 || bl1 != "v1.0.0\n" {
		t.Fatalf("list: %d %q", rl1.StatusCode, bl1)
	}
	rl2, _ := env.Request(t, "GET", "/artifacts/go/golang/github.com/!azure/pkg/@v/list", agent, "")
	if rl2.StatusCode != 200 || upstreamHits.Load() != 1 {
		t.Fatalf("list cached: %d hits=%d", rl2.StatusCode, upstreamHits.Load())
	}
	now = now.Add(15 * time.Minute)
	rl3, _ := env.Request(t, "GET", "/artifacts/go/golang/github.com/!azure/pkg/@v/list", agent, "")
	if rl3.StatusCode != 200 || upstreamHits.Load() != 2 {
		t.Fatalf("list revalidation: %d hits=%d", rl3.StatusCode, upstreamHits.Load())
	}

	// Non-canonical query passes through uncached.
	rq, bq := env.Request(t, "GET", "/artifacts/go/golang/github.com/!azure/pkg/@v/main.info", agent, "")
	if rq.StatusCode != 200 || bq == "" {
		t.Fatalf("query info: %d %q", rq.StatusCode, bq)
	}

	// Canonical files cached immutably.
	hitsBefore := upstreamHits.Load()
	for _, kind := range []string{"info", "mod", "zip"} {
		r, _ := env.Request(t, "GET", "/artifacts/go/golang/github.com/!azure/pkg/@v/v1.0.0."+kind, agent, "")
		if r.StatusCode != 200 {
			t.Fatalf("GET .%s: %d", kind, r.StatusCode)
		}
		rAgain, _ := env.Request(t, "GET", "/artifacts/go/golang/github.com/!azure/pkg/@v/v1.0.0."+kind, agent, "")
		if rAgain.StatusCode != 200 {
			t.Fatalf("GET cached .%s: %d", kind, rAgain.StatusCode)
		}
	}
	if upstreamHits.Load() != hitsBefore+3 {
		t.Fatalf("expected exactly 3 upstream file hits, got %d", upstreamHits.Load()-hitsBefore)
	}

	// Sumdb supported & passthrough.
	rs, bs := env.Request(t, "GET", "/artifacts/go/golang/sumdb/sum.golang.org/supported", agent, "")
	if rs.StatusCode != 200 || bs != "" || sumdbHits.Load() != 0 {
		t.Fatalf("sumdb supported: %d %q hits=%d", rs.StatusCode, bs, sumdbHits.Load())
	}
	rsl, _ := env.Request(t, "GET", "/artifacts/go/golang/sumdb/sum.golang.org/latest", agent, "")
	rslu, _ := env.Request(t, "GET", "/artifacts/go/golang/sumdb/sum.golang.org/lookup/github.com/!azure/pkg@v1.0.0", agent, "")
	if rsl.StatusCode != 200 || rslu.StatusCode != 200 || sumdbHits.Load() != 2 {
		t.Fatalf("sumdb passthrough: latest=%d lookup=%d hits=%d", rsl.StatusCode, rslu.StatusCode, sumdbHits.Load())
	}

	// Writes to proxy repos refused with 405.
	rw, _ := env.Request(t, "PUT", "/artifacts/go/golang/example.com/x/@v/v1.0.0.mod", ci, "module example.com/x\n")
	if rw.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("PUT /artifacts/go/golang/example.com/x/@v/v1.0.0.mod: got %d, want 405", rw.StatusCode)
	}
}

func TestGoProxyCoalescesConcurrentMisses(t *testing.T) {
	var infoHits, zipHits atomic.Int32
	infoEntered := make(chan struct{})
	infoRelease := make(chan struct{})
	zipEntered := make(chan struct{})
	zipRelease := make(chan struct{})

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/example.com/concurrent/@v/list":
			if infoHits.Add(1) == 1 {
				close(infoEntered)
				<-infoRelease
			}
			_, _ = w.Write([]byte("v1.0.0\n"))
		case "/example.com/concurrent/@v/v1.0.0.zip":
			if zipHits.Add(1) == 1 {
				close(zipEntered)
				<-zipRelease
			}
			_, _ = w.Write([]byte("shared-zip-bytes"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	env := testkit.Start(t, testkit.Options{
		Families: []app.Family{repositories.Family(), gomod.Family()},
		Config: func(c *config.Config) {
			c.Mirror.GoUpstream = upstream.URL
			c.Mirror.GoDocumentTTL = 10 * time.Minute
		},
	})
	agent := env.Idp.Agent(t)

	const callers = 8
	var wg sync.WaitGroup
	errs := make(chan string, callers*2)
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, body := env.Request(t, "GET", "/artifacts/go/golang/example.com/concurrent/@v/list", agent, "")
			if res.StatusCode != http.StatusOK || body != "v1.0.0\n" {
				errs <- body
			}
		}()
	}
	<-infoEntered
	time.Sleep(25 * time.Millisecond)
	close(infoRelease)
	wg.Wait()

	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, body := env.Request(t, "GET", "/artifacts/go/golang/example.com/concurrent/@v/v1.0.0.zip", agent, "")
			if res.StatusCode != http.StatusOK || body != "shared-zip-bytes" {
				errs <- body
			}
		}()
	}
	<-zipEntered
	time.Sleep(25 * time.Millisecond)
	close(zipRelease)
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatalf("concurrent request failed: %q", e)
	}
	if got := infoHits.Load(); got != 1 {
		t.Fatalf("list upstream hits = %d, want 1", got)
	}
	if got := zipHits.Load(); got != 1 {
		t.Fatalf("zip upstream hits = %d, want 1", got)
	}

	// Repeat reads hit upstream 0 additional times.
	if res, _ := env.Request(t, "GET", "/artifacts/go/golang/example.com/concurrent/@v/list", agent, ""); res.StatusCode != 200 {
		t.Fatalf("repeat list: %d", res.StatusCode)
	}
	if res, _ := env.Request(t, "GET", "/artifacts/go/golang/example.com/concurrent/@v/v1.0.0.zip", agent, ""); res.StatusCode != 200 {
		t.Fatalf("repeat zip: %d", res.StatusCode)
	}
	if infoHits.Load() != 1 || zipHits.Load() != 1 {
		t.Fatalf("repeat read hit upstream: list=%d zip=%d", infoHits.Load(), zipHits.Load())
	}
}

// lateCaller drives the losing interleaving: caller A leads and blocks in
// upstream; caller B misses the cache while A is in flight and is parked
// before coalescing; A finishes and stores; B is then released. B must serve
// from the cache A filled rather than lead a second upstream fetch.
func lateCaller(t *testing.T, upstreamURL, path, want string, entered, release chan struct{}, hits *atomic.Int32) {
	t.Helper()
	const timeout = 10 * time.Second
	env := testkit.Start(t, testkit.Options{
		Families: []app.Family{repositories.Family(), gomod.Family()},
		Config: func(c *config.Config) {
			c.Mirror.GoUpstream = upstreamURL
			c.Mirror.GoDocumentTTL = 10 * time.Minute
		},
	})
	agent := env.Idp.Agent(t)

	var calls atomic.Int32
	parked := make(chan struct{})
	releaseB := make(chan struct{})
	t.Cleanup(gomod.SetAfterCacheMiss(func(string, string) {
		if calls.Add(1) == 2 {
			close(parked)
			<-releaseB
		}
	}))

	type result struct {
		status int
		body   string
	}
	do := func() chan result {
		c := make(chan result, 1)
		go func() {
			res, body := env.Request(t, "GET", path, agent, "")
			c <- result{res.StatusCode, body}
		}()
		return c
	}
	wait := func(c chan result, what string) result {
		select {
		case r := <-c:
			return r
		case <-time.After(timeout):
			t.Fatalf("timed out waiting for %s", what)
			return result{}
		}
	}
	waitCh := func(c chan struct{}, what string) {
		select {
		case <-c:
		case <-time.After(timeout):
			t.Fatalf("timed out waiting for %s", what)
		}
	}

	a := do()
	waitCh(entered, "caller A to reach upstream")
	b := do()
	waitCh(parked, "caller B to park after its cache miss")
	close(release)
	if r := wait(a, "caller A"); r.status != http.StatusOK || r.body != want {
		t.Fatalf("caller A: %d %q", r.status, r.body)
	}
	close(releaseB)
	if r := wait(b, "caller B"); r.status != http.StatusOK || r.body != want {
		t.Fatalf("caller B: %d %q", r.status, r.body)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("upstream hits = %d, want 1", got)
	}
}

func TestGoProxyDocumentLateCallerDoesNotRefetch(t *testing.T) {
	var hits atomic.Int32
	entered := make(chan struct{})
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/example.com/latedoc/@v/list" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if hits.Add(1) == 1 {
			close(entered)
			<-release
		}
		_, _ = w.Write([]byte("v1.0.0\n"))
	}))
	t.Cleanup(upstream.Close)
	lateCaller(t, upstream.URL, "/artifacts/go/golang/example.com/latedoc/@v/list", "v1.0.0\n", entered, release, &hits)
}

func TestGoProxyFileLateCallerDoesNotRefetch(t *testing.T) {
	var hits atomic.Int32
	entered := make(chan struct{})
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/example.com/latefile/@v/v1.0.0.zip" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if hits.Add(1) == 1 {
			close(entered)
			<-release
		}
		_, _ = w.Write([]byte("late-zip-bytes"))
	}))
	t.Cleanup(upstream.Close)
	lateCaller(t, upstream.URL, "/artifacts/go/golang/example.com/latefile/@v/v1.0.0.zip", "late-zip-bytes", entered, release, &hits)
}

// Beside another module prefix the platform's own domain stays internal too:
// neither name reaches the upstream (qits-4823).
func TestGoProxyKeepsBothPrefixes(t *testing.T) {
	const sources = "qits.example.org"
	for set, internal := range map[string][]string{"": {"qits." + testkit.Domain}, sources: {sources, "qits." + testkit.Domain}} {
		var hits atomic.Int32
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			_, _ = w.Write([]byte("v1.0.0\n"))
		}))
		defer upstream.Close()
		env := testkit.Start(t, testkit.Options{
			Families: []app.Family{repositories.Family(), gomod.Family()},
			Config:   func(c *config.Config) { c.GoPrefix, c.Mirror.GoUpstream = set, upstream.URL },
		})
		get := func(module string) int {
			res, _ := env.Request(t, "GET", "/artifacts/go/golang/"+module+"/@v/list", env.Idp.Agent(t), "")
			return res.StatusCode
		}
		for _, p := range internal {
			if code := get(p + "/lib"); code != http.StatusNotFound || hits.Load() != 0 {
				t.Errorf("prefix %q: %s/lib answered %d with %d upstream requests", set, p, code, hits.Load())
			}
		}
		if code := get("example.com/lib"); code != http.StatusOK || hits.Load() != 1 {
			t.Errorf("prefix %q: a public module answered %d with %d upstream requests", set, code, hits.Load())
		}
	}
}
