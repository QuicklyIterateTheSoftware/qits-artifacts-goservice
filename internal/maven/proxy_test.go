package maven_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/config"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/maven"
)

func TestMavenProxyCentralAndGoogleUpstreams(t *testing.T) {
	var centralHits, googleHits atomic.Int32
	central := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		centralHits.Add(1)
		switch r.URL.Path {
		case "/org/example/lib/maven-metadata.xml":
			if r.Header.Get("If-None-Match") == `"v1"` {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", `"v1"`)
			_, _ = w.Write([]byte(`<metadata><groupId>org.example</groupId><artifactId>lib</artifactId><versioning><versions><version>1.0.0</version></versions></versioning></metadata>`))
		case "/org/example/lib/1.0.0/lib-1.0.0.jar":
			_, _ = w.Write([]byte("central jar bytes"))
		case "/org/example/lib/1.0.0/lib-1.0.0.jar.sha1":
			_, _ = w.Write([]byte("deadbeef"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer central.Close()

	google := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		googleHits.Add(1)
		if r.URL.Path == "/com/android/tools/build/gradle/8.0.0/gradle-8.0.0.pom" {
			_, _ = w.Write([]byte("<project>agp</project>"))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer google.Close()

	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	s := start(t, func(c *config.Config) {
		c.Mirror.MavenUpstream = central.URL
		c.Mirror.MavenUpstreams = map[string]string{
			"central": central.URL,
			"google":  google.URL,
		}
		c.Mirror.MavenMetadataTTL = 5 * time.Minute
	})
	s.Deps.Now = func() time.Time { return now }

	// Pull through /artifacts/maven/central and verify removed /mirror/maven/ returns 404.
	res, body := s.send("GET", "", s.agent, nil)
	_ = res
	r1, b1 := s.Env.Request(t, "GET", "/artifacts/maven/central/org/example/lib/1.0.0/lib-1.0.0.jar", s.agent, "")
	if r1.StatusCode != 200 || b1 != "central jar bytes" {
		t.Fatalf("central jar: %d %q", r1.StatusCode, b1)
	}
	// Second read hits local cache, not upstream.
	r2, b2 := s.Env.Request(t, "GET", "/artifacts/maven/central/org/example/lib/1.0.0/lib-1.0.0.jar", s.agent, "")
	if r2.StatusCode != 200 || b2 != "central jar bytes" {
		t.Fatalf("cached central jar: %d %q", r2.StatusCode, b2)
	}
	if r404Alias, _ := s.Env.Request(t, "GET", "/mirror/maven/central/org/example/lib/1.0.0/lib-1.0.0.jar", s.agent, ""); r404Alias.StatusCode != http.StatusNotFound {
		t.Fatalf("removed mirror maven alias: got %d, want 404", r404Alias.StatusCode)
	}
	if got := centralHits.Load(); got != 1 {
		t.Fatalf("expected 1 upstream hit for cached jar, got %d", got)
	}

	// Checksum for a cached artifact is answered from stored hashes without hitting upstream.
	rc, bc := s.Env.Request(t, "GET", "/artifacts/maven/central/org/example/lib/1.0.0/lib-1.0.0.jar.sha1", s.agent, "")
	if rc.StatusCode != 200 || bc != digest("sha1", "central jar bytes") || centralHits.Load() != 1 {
		t.Fatalf("artifact checksum: %d %q hits=%d", rc.StatusCode, bc, centralHits.Load())
	}

	// Metadata caching, derived checksum, and 304 revalidation after TTL.
	rm, bm := s.Env.Request(t, "GET", "/artifacts/maven/central/org/example/lib/maven-metadata.xml", s.agent, "")
	if rm.StatusCode != 200 || !strings.Contains(bm, "<version>1.0.0</version>") {
		t.Fatalf("metadata: %d %q", rm.StatusCode, bm)
	}
	rmc, bmc := s.Env.Request(t, "GET", "/artifacts/maven/central/org/example/lib/maven-metadata.xml.sha256", s.agent, "")
	if rmc.StatusCode != 200 || bmc != digest("sha256", bm) {
		t.Fatalf("metadata sha256: %d %q", rmc.StatusCode, bmc)
	}
	hitsBefore := centralHits.Load()
	now = now.Add(10 * time.Minute)
	rm2, _ := s.Env.Request(t, "GET", "/artifacts/maven/central/org/example/lib/maven-metadata.xml", s.agent, "")
	if rm2.StatusCode != 200 || centralHits.Load() != hitsBefore+1 {
		t.Fatalf("expected 1 conditional revalidation hit, status=%d hits=%d->%d", rm2.StatusCode, hitsBefore, centralHits.Load())
	}

	// Google Maven proxy hits google upstream.
	rg, bg := s.Env.Request(t, "GET", "/artifacts/maven/google/com/android/tools/build/gradle/8.0.0/gradle-8.0.0.pom", s.agent, "")
	if rg.StatusCode != 200 || bg != "<project>agp</project>" || googleHits.Load() != 1 {
		t.Fatalf("google maven: %d %q hits=%d", rg.StatusCode, bg, googleHits.Load())
	}

	// Writes to proxy repos are refused with 405.
	ci := s.Idp.CIRun(t)
	rw, _ := s.Env.Request(t, "PUT", "/artifacts/maven/central/org/example/x/1.0/x-1.0.jar", ci, "nope")
	if rw.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("PUT /artifacts/maven/central/org/example/x/1.0/x-1.0.jar: got %d, want 405", rw.StatusCode)
	}

	// Cold 404 is returned directly (not negatively cached).
	r404, _ := s.Env.Request(t, "GET", "/artifacts/maven/central/org/example/missing/1.0/missing-1.0.jar", s.agent, "")
	if r404.StatusCode != http.StatusNotFound {
		t.Fatalf("cold 404: got %d", r404.StatusCode)
	}

	// Self-healing when file is deleted from disk.
	volFile := filepath.Join(s.Data, "maven", "central", "org", "example", "lib", "1.0.0", "lib-1.0.0.jar")
	if err := os.Remove(volFile); err != nil {
		t.Fatal(err)
	}
	rh, bh := s.Env.Request(t, "GET", "/artifacts/maven/central/org/example/lib/1.0.0/lib-1.0.0.jar", s.agent, "")
	if rh.StatusCode != 200 || bh != "central jar bytes" {
		t.Fatalf("self-heal failed: %d %q", rh.StatusCode, bh)
	}

	// Source column on proxy files is 'upstream'.
	row, err := s.Deps.Files.Get(context.Background(), "maven/central/org/example/lib/1.0.0/lib-1.0.0.jar")
	if err != nil || row.Source != "upstream" {
		t.Fatalf("stored_file row: %+v %v", row, err)
	}
	_ = body
}

func TestMavenProxyCachedChecksumFallbackOnUpstream429(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/org/example/fallback/1.0.0/fallback-1.0.0.jar":
			_, _ = w.Write([]byte("cached artifact payload"))
		case "/org/example/fallback/1.0.0/fallback-1.0.0.jar.sha1":
			w.Header().Set("Retry-After", "10")
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	s := start(t, func(c *config.Config) {
		c.Mirror.MavenUpstream = srv.URL
		c.Mirror.MavenUpstreams = map[string]string{"central": srv.URL}
	})

	rJar, bJar := s.Env.Request(t, "GET", "/artifacts/maven/central/org/example/fallback/1.0.0/fallback-1.0.0.jar", s.agent, "")
	if rJar.StatusCode != http.StatusOK || bJar != "cached artifact payload" {
		t.Fatalf("jar: %d %q", rJar.StatusCode, bJar)
	}
	rSha, bSha := s.Env.Request(t, "GET", "/artifacts/maven/central/org/example/fallback/1.0.0/fallback-1.0.0.jar.sha1", s.agent, "")
	if rSha.StatusCode != http.StatusOK || bSha != digest("sha1", bJar) {
		t.Fatalf("sha1 fallback: %d %q, want 200 %q", rSha.StatusCode, bSha, digest("sha1", bJar))
	}
}

func TestMavenProxyCoalescesConcurrentMisses(t *testing.T) {
	var hits atomic.Int32
	entered := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/org/example/concurrent/1.0.0/concurrent-1.0.0.jar" {
			if hits.Add(1) == 1 {
				close(entered)
				<-release
			}
			_, _ = w.Write([]byte("shared jar bytes"))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	s := start(t, func(c *config.Config) {
		c.Mirror.MavenUpstream = srv.URL
		c.Mirror.MavenUpstreams = map[string]string{"central": srv.URL}
	})

	const callers = 4
	var wg sync.WaitGroup
	errs := make(chan string, callers)
	for i := range callers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			res, body := s.Env.Request(t, "GET", "/artifacts/maven/central/org/example/concurrent/1.0.0/concurrent-1.0.0.jar", s.agent, "")
			if res.StatusCode != http.StatusOK || body != "shared jar bytes" {
				errs <- strings.Join([]string{body}, "")
			}
			_ = idx
		}(i)
	}
	<-entered
	time.Sleep(25 * time.Millisecond)
	close(release)
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatalf("concurrent miss failed: %q", e)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("upstream hits = %d, want 1", got)
	}
}

func TestMavenProxyCoalescesConcurrentMetadataMisses(t *testing.T) {
	var hits atomic.Int32
	entered := make(chan struct{})
	release := make(chan struct{})
	metaXML := `<metadata><groupId>org.example</groupId><artifactId>meta</artifactId><versioning><versions><version>1.0.0</version></versions></versioning></metadata>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/org/example/meta/maven-metadata.xml" {
			if hits.Add(1) == 1 {
				close(entered)
				<-release
			}
			_, _ = w.Write([]byte(metaXML))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	s := start(t, func(c *config.Config) {
		c.Mirror.MavenUpstream = srv.URL
		c.Mirror.MavenUpstreams = map[string]string{"central": srv.URL}
		c.Mirror.MavenMetadataTTL = 10 * time.Minute
	})

	const callers = 6
	var wg sync.WaitGroup
	errs := make(chan string, callers)
	for i := range callers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			p := "/artifacts/maven/central/org/example/meta/maven-metadata.xml"
			want := metaXML
			if idx%2 == 1 {
				p += ".sha1"
				want = digest("sha1", metaXML)
			}
			res, body := s.Env.Request(t, "GET", p, s.agent, "")
			if res.StatusCode != http.StatusOK || body != want {
				errs <- body
			}
		}(i)
	}
	<-entered
	time.Sleep(25 * time.Millisecond)
	close(release)
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatalf("concurrent metadata miss failed: %q", e)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("upstream metadata hits = %d, want 1", got)
	}
	// Repeat read hits upstream 0 additional times.
	if res, _ := s.Env.Request(t, "GET", "/artifacts/maven/central/org/example/meta/maven-metadata.xml", s.agent, ""); res.StatusCode != 200 {
		t.Fatalf("repeat metadata: %d", res.StatusCode)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("repeat metadata hit upstream: hits=%d", got)
	}
}

// lateCaller drives the losing interleaving: caller A leads and blocks in
// upstream; caller B misses the cache while A is in flight and is parked
// before coalescing; A finishes and stores; B is then released. B must serve
// from the cache A filled rather than lead a second upstream fetch.
func lateCaller(t *testing.T, upstreamURL, wantKind, path, want string, entered, release chan struct{}, hits *atomic.Int32) {
	t.Helper()
	const timeout = 10 * time.Second
	s := start(t, func(c *config.Config) {
		c.Mirror.MavenUpstream = upstreamURL
		c.Mirror.MavenUpstreams = map[string]string{"central": upstreamURL}
		c.Mirror.MavenMetadataTTL = 10 * time.Minute
	})

	var calls atomic.Int32
	parked := make(chan struct{})
	releaseB := make(chan struct{})
	var closeAOnce, closeBOnce sync.Once
	closeA := func() { closeAOnce.Do(func() { close(release) }) }
	closeB := func() { closeBOnce.Do(func() { close(releaseB) }) }
	t.Cleanup(func() {
		closeA()
		closeB()
	})
	t.Cleanup(maven.SetAfterCacheMiss(func(kind, _ string) {
		if kind != wantKind {
			return
		}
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
			res, body := s.Env.Request(t, "GET", path, s.agent, "")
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
	closeA()
	if r := wait(a, "caller A"); r.status != http.StatusOK || r.body != want {
		t.Fatalf("caller A: %d %q", r.status, r.body)
	}
	closeB()
	if r := wait(b, "caller B"); r.status != http.StatusOK || r.body != want {
		t.Fatalf("caller B: %d %q", r.status, r.body)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("upstream hits = %d, want 1", got)
	}
}

func TestMavenProxyMetadataLateCallerDoesNotRefetch(t *testing.T) {
	var hits atomic.Int32
	entered := make(chan struct{})
	release := make(chan struct{})
	metaXML := `<metadata><groupId>org.example</groupId><artifactId>latemeta</artifactId><versioning><versions><version>1.0.0</version></versions></versioning></metadata>`
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/org/example/latemeta/maven-metadata.xml" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if hits.Add(1) == 1 {
			close(entered)
			<-release
		}
		_, _ = w.Write([]byte(metaXML))
	}))
	t.Cleanup(upstream.Close)
	lateCaller(t, upstream.URL, "meta", "/artifacts/maven/central/org/example/latemeta/maven-metadata.xml", metaXML, entered, release, &hits)
}

func TestMavenProxyFileLateCallerDoesNotRefetch(t *testing.T) {
	var hits atomic.Int32
	entered := make(chan struct{})
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/org/example/latefile/1.0.0/latefile-1.0.0.jar" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if hits.Add(1) == 1 {
			close(entered)
			<-release
		}
		_, _ = w.Write([]byte("late-jar-bytes"))
	}))
	t.Cleanup(upstream.Close)
	lateCaller(t, upstream.URL, "file", "/artifacts/maven/central/org/example/latefile/1.0.0/latefile-1.0.0.jar", "late-jar-bytes", entered, release, &hits)
}
