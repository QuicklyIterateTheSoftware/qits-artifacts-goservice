package gomod_test

import (
	"net/http"
	"net/http/httptest"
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
