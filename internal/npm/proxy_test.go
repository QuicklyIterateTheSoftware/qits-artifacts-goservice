package npm_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/config"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/npm"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

func TestNpmProxyPackumentRewriteTarballAndWriteRefusal(t *testing.T) {
	var packHits, tgzHits atomic.Int32
	var upstream *httptest.Server
	upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/@scope/pkg", "/@scope%2fpkg":
			packHits.Add(1)
			if r.Header.Get("If-None-Match") == `"p1"` {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", `"p1"`)
			_, _ = w.Write([]byte(`{"name":"@scope/pkg","dist-tags":{"latest":"1.0.0"},"versions":{"1.0.0":{"name":"@scope/pkg","version":"1.0.0","dist":{"tarball":"` + upstream.URL + `/@scope/pkg/-/pkg-1.0.0.tgz","integrity":"sha512-abc","shasum":"123"}}}}`))
		case "/@scope/pkg/-/pkg-1.0.0.tgz":
			tgzHits.Add(1)
			_, _ = w.Write([]byte("fake-tgz-bytes"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	env := testkit.Start(t, testkit.Options{
		Families: []app.Family{repositories.Family(), npm.Family()},
		Now:      func() time.Time { return now },
		Config: func(c *config.Config) {
			c.Mirror.NPMUpstream = upstream.URL
			c.Mirror.NPMPackumentTTL = 5 * time.Minute
		},
	})
	agent := env.Idp.Agent(t)
	ci := env.Idp.CIRun(t)

	// Packument via /artifacts/npm/npmjs rewrites dist.tarball to /artifacts/npm/npmjs/...; removed /npm/npmjs returns 404.
	r404Alias, _ := env.Request(t, "GET", "/npm/npmjs/@scope%2fpkg", agent, "")
	if r404Alias.StatusCode != http.StatusNotFound || packHits.Load() != 0 {
		t.Fatalf("removed /npm/npmjs alias: status=%d hits=%d", r404Alias.StatusCode, packHits.Load())
	}
	r1, b1 := env.Request(t, "GET", "/artifacts/npm/npmjs/@scope%2fpkg", agent, "")
	if r1.StatusCode != 200 {
		t.Fatalf("GET /artifacts/npm/npmjs: %d %s", r1.StatusCode, b1)
	}
	var p1 struct {
		Versions map[string]struct {
			Dist struct {
				Tarball   string `json:"tarball"`
				Integrity string `json:"integrity"`
			} `json:"dist"`
		} `json:"versions"`
	}
	if err := json.Unmarshal([]byte(b1), &p1); err != nil {
		t.Fatalf("invalid rewritten json: %v: %s", err, b1)
	}
	wantTgz1 := env.URL + "/artifacts/npm/npmjs/@scope/pkg/-/pkg-1.0.0.tgz"
	if got := p1.Versions["1.0.0"].Dist.Tarball; got != wantTgz1 {
		t.Fatalf("tarball url = %q, want %q", got, wantTgz1)
	}
	if got := p1.Versions["1.0.0"].Dist.Integrity; got != "sha512-abc" {
		t.Fatalf("integrity altered: %q", got)
	}

	// Second request within TTL hits DB cache, and rewrites to /artifacts/npm/npmjs/...
	r2, b2 := env.Request(t, "GET", "/artifacts/npm/npmjs/@scope/pkg", agent, "")
	if r2.StatusCode != 200 || packHits.Load() != 1 {
		t.Fatalf("cached packument: status=%d hits=%d", r2.StatusCode, packHits.Load())
	}
	if !strings.Contains(b2, env.URL+"/artifacts/npm/npmjs/@scope/pkg/-/pkg-1.0.0.tgz") {
		t.Fatalf("artifacts mount rewrite wrong: %s", b2)
	}

	// Dist-tags endpoint works on proxy repo.
	rdt, bdt := env.Request(t, "GET", "/artifacts/npm/npmjs/-/package/@scope%2fpkg/dist-tags", agent, "")
	if rdt.StatusCode != 200 || bdt != `{"latest":"1.0.0"}` {
		t.Fatalf("dist-tags: %d %s", rdt.StatusCode, bdt)
	}

	// Advance clock past TTL -> 304 revalidation.
	now = now.Add(6 * time.Minute)
	r3, _ := env.Request(t, "GET", "/artifacts/npm/npmjs/@scope/pkg", agent, "")
	if r3.StatusCode != 200 || packHits.Load() != 2 {
		t.Fatalf("expected 304 revalidation: status=%d hits=%d", r3.StatusCode, packHits.Load())
	}

	// Tarball pull-through and immutable caching.
	rt1, bt1 := env.Request(t, "GET", "/artifacts/npm/npmjs/@scope/pkg/-/pkg-1.0.0.tgz", agent, "")
	if rt1.StatusCode != 200 || bt1 != "fake-tgz-bytes" || !strings.HasPrefix(rt1.Header.Get("X-Npm-Integrity"), "sha512-") {
		t.Fatalf("tarball 1: %d %q hdr=%v", rt1.StatusCode, bt1, rt1.Header)
	}
	rt2, bt2 := env.Request(t, "GET", "/artifacts/npm/npmjs/@scope/pkg/-/pkg-1.0.0.tgz", agent, "")
	if rt2.StatusCode != 200 || bt2 != "fake-tgz-bytes" || tgzHits.Load() != 1 {
		t.Fatalf("tarball 2 cached: %d hits=%d", rt2.StatusCode, tgzHits.Load())
	}

	// Cold 404 returns 404.
	r404, _ := env.Request(t, "GET", "/artifacts/npm/npmjs/no-such-pkg", agent, "")
	if r404.StatusCode != 404 {
		t.Fatalf("cold 404: got %d", r404.StatusCode)
	}

	// DeleteProxyVersion writes NO tombstone.
	if err := npm.DeleteProxyVersion(context.Background(), env.Deps, "npmjs", "@scope/pkg", "1.0.0"); err != nil {
		t.Fatal(err)
	}
	if _, err := env.Deps.Queries().NpmGetTombstone(context.Background(), store.NpmGetTombstoneParams{
		Repository:  "npmjs",
		PackageName: "@scope/pkg",
		Version:     "1.0.0",
	}); err == nil {
		t.Fatal("proxy version delete unexpectedly wrote a tombstone")
	}

	// Writes to proxy repos return 405.
	for _, p := range []string{"/artifacts/npm/npmjs/foo", "/artifacts/npm/npmjs/-/package/foo/dist-tags/latest"} {
		rw, _ := env.Request(t, "PUT", p, ci, "{}")
		if rw.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("PUT %s: got %d, want 405", p, rw.StatusCode)
		}
	}
}

func TestNpmProxyCoalescesConcurrentMisses(t *testing.T) {
	var packHits, tgzHits atomic.Int32
	packEntered := make(chan struct{})
	packRelease := make(chan struct{})
	tgzEntered := make(chan struct{})
	tgzRelease := make(chan struct{})

	var upstream *httptest.Server
	upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/concurrent-pkg":
			if packHits.Add(1) == 1 {
				close(packEntered)
				<-packRelease
			}
			_, _ = w.Write([]byte(`{"name":"concurrent-pkg","dist-tags":{"latest":"1.0.0"},"versions":{"1.0.0":{"name":"concurrent-pkg","version":"1.0.0","dist":{"tarball":"` + upstream.URL + `/concurrent-pkg/-/concurrent-pkg-1.0.0.tgz","integrity":"sha512-abc","shasum":"123"}}}}`))
		case "/concurrent-pkg/-/concurrent-pkg-1.0.0.tgz":
			if tgzHits.Add(1) == 1 {
				close(tgzEntered)
				<-tgzRelease
			}
			_, _ = w.Write([]byte("shared-tgz-bytes"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	env := testkit.Start(t, testkit.Options{
		Families: []app.Family{repositories.Family(), npm.Family()},
		Config: func(c *config.Config) {
			c.Mirror.NPMUpstream = upstream.URL
			c.Mirror.NPMPackumentTTL = 5 * time.Minute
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
			res, body := env.Request(t, "GET", "/artifacts/npm/npmjs/concurrent-pkg", agent, "")
			if res.StatusCode != http.StatusOK || !strings.Contains(body, `"concurrent-pkg"`) {
				errs <- body
			}
		}()
	}
	<-packEntered
	time.Sleep(25 * time.Millisecond)
	close(packRelease)
	wg.Wait()

	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, body := env.Request(t, "GET", "/artifacts/npm/npmjs/concurrent-pkg/-/concurrent-pkg-1.0.0.tgz", agent, "")
			if res.StatusCode != http.StatusOK || body != "shared-tgz-bytes" {
				errs <- body
			}
		}()
	}
	<-tgzEntered
	time.Sleep(25 * time.Millisecond)
	close(tgzRelease)
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatalf("concurrent request failed: %q", e)
	}
	if got := packHits.Load(); got != 1 {
		t.Fatalf("packument upstream hits = %d, want 1", got)
	}
	if got := tgzHits.Load(); got != 1 {
		t.Fatalf("tarball upstream hits = %d, want 1", got)
	}

	// Repeat reads hit upstream 0 additional times.
	if res, _ := env.Request(t, "GET", "/artifacts/npm/npmjs/concurrent-pkg", agent, ""); res.StatusCode != 200 {
		t.Fatalf("repeat packument: %d", res.StatusCode)
	}
	if res, _ := env.Request(t, "GET", "/artifacts/npm/npmjs/concurrent-pkg/-/concurrent-pkg-1.0.0.tgz", agent, ""); res.StatusCode != 200 {
		t.Fatalf("repeat tarball: %d", res.StatusCode)
	}
	if packHits.Load() != 1 || tgzHits.Load() != 1 {
		t.Fatalf("repeat read hit upstream: pack=%d tgz=%d", packHits.Load(), tgzHits.Load())
	}
}
