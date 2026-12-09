package docs_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/docs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/ingress"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
)

// java is the Java service of these tests: this same family on its own
// database and volume, reached without a gate. The golden masters show that
// the family answers as the Java service does, so it can stand in for it.
// The switches make it fail in the ways the real one can.
type java struct {
	env     *testkit.Env
	handler http.Handler

	mu          sync.Mutex
	requests    []string // "METHOD path"
	credentials []string
	down        atomic.Bool  // every request answers 500
	broken      atomic.Value // a path whose body is cut short
	missing     atomic.Value // a path that answers 404 although it is listed
	gets        atomic.Int32
}

func newJava(t *testing.T) *java {
	env := start(t, nil, nil)
	d := *env.Deps
	d.Guard = &ingress.PublishGuard{}
	mux := http.NewServeMux()
	docs.Register(mux, &d)
	j := &java{env: env, handler: mux}
	j.broken.Store("")
	j.missing.Store("")
	return j
}

func (j *java) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	j.mu.Lock()
	j.requests = append(j.requests, r.Method+" "+r.URL.Path)
	j.credentials = append(j.credentials, r.Header.Get("Authorization"))
	j.mu.Unlock()
	if r.Method == http.MethodGet {
		j.gets.Add(1)
	}
	switch {
	case j.down.Load():
		http.Error(w, "the database is away", http.StatusInternalServerError)
	case r.URL.Path == j.missing.Load():
		http.NotFound(w, r)
	case r.URL.Path == j.broken.Load() && r.Method == http.MethodGet:
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Length", "1000")
		_, _ = w.Write([]byte("cut short"))
	default:
		j.handler.ServeHTTP(w, r)
	}
}

// asked reports how often the Java service got the request.
func (j *java) asked(request string) int {
	j.mu.Lock()
	defer j.mu.Unlock()
	n := 0
	for _, r := range j.requests {
		if r == request {
			n++
		}
	}
	return n
}

func (j *java) lastCredential() string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.credentials[len(j.credentials)-1]
}

// publish puts a version into the Java store, at a given time.
func (j *java) publish(t *testing.T, name, version string, content map[string]string, meta map[string]string, at time.Time) {
	t.Helper()
	req, _ := http.NewRequest("PUT", "/artifacts/docs/docs/"+name+"/-/"+version, bytes.NewReader(site(t, content)))
	for k, v := range meta {
		req.Header["X-Artifacts-Meta-"+k] = []string{v}
	}
	rec := newRecorder()
	j.handler.ServeHTTP(rec, req)
	if rec.status != 201 {
		t.Fatalf("seeding the Java store: %d %s", rec.status, rec.body.String())
	}
	if _, err := j.env.Pool.Exec(context.Background(), `UPDATE docs_site SET published_at = $1 WHERE name = $2 AND version = $3`, at, name, version); err != nil {
		t.Fatal(err)
	}
}

// eventually waits for the copy that is committed after the last byte went out.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for i := 0; i < 300; i++ {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s did not happen", what)
}

func storedFiles(t *testing.T, env *testkit.Env, name, version string) int {
	t.Helper()
	list, err := docs.Files(context.Background(), env.Pool, "docs", name, version)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, f := range list {
		if f.Stored {
			n++
		}
	}
	return n
}

var javaTime = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

// A version that lives only in the Java service: read through, copied file
// by file, present for a publish, and part of every list.
func TestCopyOnRead(t *testing.T) {
	old := newJava(t)
	old.publish(t, "@qits/ui", "1.0", map[string]string{"index.html": "<h1>old</h1>", "assets/app.js": "let old", "openapi.yml": "old: true"},
		map[string]string{"git.branch.name": "main", "git.repository.name": "qits-ui-jslib", "content.hash": "sha256:" + strings.Repeat("a", 64)}, javaTime)
	old.publish(t, "only-there", "1.0", map[string]string{"index.html": "there"}, nil, javaTime.Add(time.Hour))
	env := start(t, old, nil)
	agent, ci := env.Idp.Agent(t), env.Idp.CIRun(t)
	const base = "/artifacts/docs/docs/@qits/ui"

	// The version document comes through, and its description is copied.
	res, body := send(t, env, "GET", base+"/-/1.0", agent, nil, nil)
	want := `{"name":"@qits/ui","version":"1.0","fileCount":3,"totalBytes":28,"publishedAt":"2026-06-01T12:00:00Z",` +
		`"metadata":{"content.hash":"sha256:` + strings.Repeat("a", 64) + `","git.branch.name":"main","git.repository.name":"qits-ui-jslib"},` +
		`"files":["assets/app.js","index.html","openapi.yml"]}`
	if res.StatusCode != 200 || body != want {
		t.Fatalf("the version document of a Java-only version: %d %s", res.StatusCode, body)
	}
	// The service's own bearer goes there, never the caller's.
	if got := old.lastCredential(); got != "Bearer "+env.Idp.Own(t) || got == "Bearer "+agent {
		t.Errorf("the Java service did not get the service's own bearer: %q", got)
	}
	v := mustVersions(t, env)["@qits/ui@1.0"]
	if v.Source != files.SourceUpstream || !v.PublishedAt.Equal(javaTime) || v.StoredFiles != 0 || v.FileCount != 3 || v.Meta["git.branch.name"] != "main" {
		t.Errorf("the copied description: %+v", v)
	}
	if res, _ := send(t, env, "GET", base+"/-/1.0", agent, nil, nil); res.StatusCode != 200 || old.asked("GET "+base+"/-/1.0") != 1 {
		t.Errorf("the second read of the version document asked the Java service again (%d times)", old.asked("GET "+base+"/-/1.0"))
	}

	// A file: served from the Java service the first time, kept, local after that.
	res, body = send(t, env, "GET", base+"/-/1.0/index.html", agent, nil, nil)
	etag := res.Header.Get("ETag")
	if res.StatusCode != 200 || body != "<h1>old</h1>" || res.Header.Get(upstream.Header) != "java" || res.Header.Get("Content-Type") != "text/html; charset=utf-8" ||
		res.Header.Get("Cache-Control") != "public, max-age=31536000, immutable" || len(etag) != 66 {
		t.Fatalf("the first read of a file: %d %q %v", res.StatusCode, body, res.Header)
	}
	eventually(t, "the copy of index.html", func() bool { return storedFiles(t, env, "@qits/ui", "1.0") == 1 })
	gets := old.gets.Load()
	res, body = send(t, env, "GET", base+"/-/1.0/index.html", agent, nil, nil)
	if res.StatusCode != 200 || body != "<h1>old</h1>" || res.Header.Get(upstream.Header) != "" || res.Header.Get("ETag") != etag ||
		res.Header.Get("Content-Type") != "text/html; charset=utf-8" || old.gets.Load() != gets {
		t.Errorf("the second read of a file: %d %q upstream=%q (the Java service got %d more GETs)", res.StatusCode, body, res.Header.Get(upstream.Header), old.gets.Load()-gets)
	}
	if raw, err := os.ReadFile(filepath.Join(env.Data, "docs", "docs", "@qits", "ui", "-", "1.0", "index.html")); err != nil || string(raw) != "<h1>old</h1>" {
		t.Errorf("the copied file on the volume: %q %v", raw, err)
	}
	row, err := env.Deps.Files.Get(context.Background(), "docs/docs/@qits/ui/-/1.0/index.html")
	if err != nil || row.Source != files.SourceUpstream || row.SizeBytes != 12 {
		t.Errorf("the copied file's row: %+v %v", row, err)
	}
	// A HEAD of a file that is not here yet is answered and stores nothing.
	if res, body := send(t, env, "HEAD", base+"/-/1.0/openapi.yml", agent, nil, nil); res.StatusCode != 200 || body != "" || res.Header.Get("Content-Length") != "9" || res.Header.Get("Content-Type") != "application/octet-stream" {
		t.Errorf("HEAD of a file in the Java store: %d %v", res.StatusCode, res.Header)
	}
	if n := storedFiles(t, env, "@qits/ui", "1.0"); n != 1 {
		t.Errorf("a HEAD stored a file: %d stored", n)
	}
	if v := mustVersions(t, env)["@qits/ui@1.0"]; v.AccessedAt == nil {
		t.Error("the reads did not move the access time")
	}
	// A path the version does not list is a 404 without asking the Java service.
	asked := old.asked("GET " + base + "/-/1.0/none.html")
	if res, body := send(t, env, "GET", base+"/-/1.0/none.html", agent, nil, nil); res.StatusCode != 404 || body != "no such file in @qits/ui@1.0: none.html" || old.asked("GET "+base+"/-/1.0/none.html") != asked {
		t.Errorf("a file the version does not list: %d %q", res.StatusCode, body)
	}
	// In neither store: the plain 404s.
	if res, body := send(t, env, "GET", base+"/-/9.9/index.html", agent, nil, nil); res.StatusCode != 404 || body != "no such file in @qits/ui@9.9: index.html" {
		t.Errorf("a version in neither store: %d %q", res.StatusCode, body)
	}
	if res, body := send(t, env, "GET", "/artifacts/docs/docs/nowhere", agent, nil, nil); res.StatusCode != 404 || body != "no such docs site: nowhere" {
		t.Errorf("a site in neither store: %d %q", res.StatusCode, body)
	}

	// A version that lives only in the Java store is published: 409, with
	// its file count, also for a version nobody has read here yet.
	bundle := site(t, map[string]string{"index.html": "new"})
	if res, body := send(t, env, "PUT", base+"/-/1.0", ci, bundle, nil); res.StatusCode != 409 || body != "version 1.0 of @qits/ui is already published (3 files); docs versions are immutable — publish a new version" {
		t.Errorf("a publish over a copied version: %d %q", res.StatusCode, body)
	}
	if res, body := send(t, env, "PUT", "/artifacts/docs/docs/only-there/-/1.0", ci, bundle, nil); res.StatusCode != 409 || body != "version 1.0 of only-there is already published (1 files); docs versions are immutable — publish a new version" {
		t.Errorf("a publish over a version only the Java service has: %d %q", res.StatusCode, body)
	}

	// The lists are the union. A new version published here is the newest.
	now := javaTime.Add(48 * time.Hour)
	env.Deps.Now = func() time.Time { return now }
	if res, body := send(t, env, "PUT", base+"/-/2.0", ci, bundle, map[string]string{"X-Artifacts-Meta-git.branch.name": "feature/x"}); res.StatusCode != 201 {
		t.Fatalf("a publish of a new version: %d %s", res.StatusCode, body)
	}
	publish(t, env, "only-here", "1.0", bundle, nil)
	res, body = send(t, env, "GET", base, agent, nil, nil)
	if res.StatusCode != 200 || !strings.HasPrefix(body, `{"name":"@qits/ui","versions":[{"name":"@qits/ui","version":"2.0","fileCount":1,"totalBytes":3,"publishedAt":"2026-06-03T12:00:00Z","metadata":{"git.branch.name":"feature/x"}},{"name":"@qits/ui","version":"1.0","fileCount":3,`) ||
		strings.Count(body, `"version":`) != 2 {
		t.Errorf("the versions of a site in both stores: %d %s", res.StatusCode, body)
	}
	for query, wantCount := range map[string]int{"meta.git.branch.name=main": 1, "meta.git.branch.name=feature%2Fx": 1, "meta.git.branch.name=none": 0} {
		if res, body := send(t, env, "GET", base+"?"+query, agent, nil, nil); res.StatusCode != 200 || strings.Count(body, `"version":`) != wantCount {
			t.Errorf("?%s: %d %s, want %d versions", query, res.StatusCode, body, wantCount)
		}
	}
	// A site only the Java service has is listed without being copied.
	if res, body := send(t, env, "GET", "/artifacts/docs/docs/only-there", agent, nil, nil); res.StatusCode != 200 || !strings.Contains(body, `"version":"1.0"`) {
		t.Errorf("the versions of a site only the Java service has: %d %s", res.StatusCode, body)
	}
	// The catalog: the copied version is counted once (by the Java service).
	res, body = send(t, env, "GET", "/artifacts/docs/docs", agent, nil, nil)
	wantCatalog := `{"sites":[` +
		`{"name":"@qits/ui","versionCount":2,"latestVersion":"2.0","latestPublishedAt":"2026-06-03T12:00:00Z"},` +
		`{"name":"only-here","versionCount":1,"latestVersion":"1.0","latestPublishedAt":"2026-06-03T12:00:00Z"},` +
		`{"name":"only-there","versionCount":1,"latestVersion":"1.0","latestPublishedAt":"2026-06-01T13:00:00Z"}]}`
	if res.StatusCode != 200 || body != wantCatalog {
		t.Errorf("the catalog of both stores: %d\n%s\nwant\n%s", res.StatusCode, body, wantCatalog)
	}

	// CopyVersion brings the rest of a version, for the day the Java service stops.
	copied, err := docs.CopyVersion(context.Background(), env.Deps, upstream.Service(), "docs", "@qits/ui", "1.0")
	if err != nil || copied != 2 {
		t.Errorf("CopyVersion: %d %v", copied, err)
	}
	if v := mustVersions(t, env)["@qits/ui@1.0"]; v.StoredFiles != 3 || v.StoredBytes != 28 {
		t.Errorf("after CopyVersion: %+v", v)
	}
	gets = old.gets.Load()
	if res, body := send(t, env, "GET", base+"/-/1.0/assets/app.js", agent, nil, nil); res.StatusCode != 200 || body != "let old" || old.gets.Load() != gets || res.Header.Get("Content-Type") != "text/javascript; charset=utf-8" {
		t.Errorf("a file after CopyVersion: %d %q", res.StatusCode, body)
	}
	// Delete removes the copy; while the Java service runs it comes back on a read.
	if gone, err := docs.Delete(context.Background(), env.Deps, "docs", "@qits/ui", "1.0"); err != nil || !gone {
		t.Errorf("Delete of a copied version: %v %v", gone, err)
	}
	if res, body := send(t, env, "GET", base+"/-/1.0/index.html", agent, nil, nil); res.StatusCode != 200 || body != "<h1>old</h1>" || res.Header.Get(upstream.Header) != "java" {
		t.Errorf("a read after the copy was deleted: %d %q", res.StatusCode, body)
	}
}

// When the Java service cannot answer, nothing is treated as absent and
// nothing broken is kept.
func TestTheJavaServiceFails(t *testing.T) {
	old := newJava(t)
	old.publish(t, "site", "1.0", map[string]string{"index.html": "<h1>old</h1>", "a.txt": "a", "gone.txt": "gone"}, nil, javaTime)
	env := start(t, old, nil)
	agent, ci := env.Idp.Agent(t), env.Idp.CIRun(t)
	publish(t, env, "local", "1.0", site(t, map[string]string{"index.html": "here"}), nil)
	const unreachable = "the Java artifact service could not answer this request"

	old.down.Store(true)
	for _, path := range []string{"/artifacts/docs/docs/site", "/artifacts/docs/docs/site/-/1.0", "/artifacts/docs/docs/site/-/1.0/index.html"} {
		env.Deps.Upstream.Resume()
		if res, body := send(t, env, "GET", path, agent, nil, nil); res.StatusCode != 502 || body != unreachable || res.Header.Get("Content-Type") != textPlain {
			t.Errorf("GET %s with the Java service down: %d %q", path, res.StatusCode, body)
		}
	}
	// The catalog and a site held here list this store alone.
	for _, path := range []string{"/artifacts/docs/docs", "/artifacts/docs/docs/local"} {
		env.Deps.Upstream.Resume()
		if res, body := send(t, env, "GET", path, agent, nil, nil); res.StatusCode != 200 || !strings.Contains(body, `"local"`) || strings.Contains(body, `"site"`) {
			t.Errorf("GET %s with the Java service down: %d %q", path, res.StatusCode, body)
		}
	}
	// What is here is still served.
	if res, body := send(t, env, "GET", "/artifacts/docs/docs/local/-/1.0/index.html", agent, nil, nil); res.StatusCode != 200 || body != "here" {
		t.Errorf("a local file with the Java service down: %d %q", res.StatusCode, body)
	}
	if res, body := send(t, env, "GET", "/artifacts/docs/docs/local/-/1.0", agent, nil, nil); res.StatusCode != 200 {
		t.Errorf("a local version with the Java service down: %d %q", res.StatusCode, body)
	}
	// A publish cannot know whether the version is taken: refused, nothing stored.
	bundle := site(t, map[string]string{"index.html": "new"})
	if res, body := send(t, env, "PUT", "/artifacts/docs/docs/site/-/1.0", ci, bundle, nil); res.StatusCode != 502 || body != unreachable {
		t.Errorf("a publish with the Java service down: %d %q", res.StatusCode, body)
	}
	if res, body := send(t, env, "PUT", "/artifacts/docs/docs/fresh/-/1.0", ci, bundle, nil); res.StatusCode != 502 || body != unreachable {
		t.Errorf("a publish of a new site with the Java service down: %d %q", res.StatusCode, body)
	}
	if versions := mustVersions(t, env); len(versions) != 1 {
		t.Errorf("versions after the refused publishes: %v", versions)
	}
	if left := tempEntries(t, env); len(left) != 0 {
		t.Errorf("temp entries left: %v", left)
	}
	old.down.Store(false)

	// A body the Java service cuts short: the transfer fails, nothing is kept.
	old.broken.Store("/artifacts/docs/docs/site/-/1.0/index.html")
	req, _ := http.NewRequest("GET", env.URL+"/artifacts/docs/docs/site/-/1.0/index.html", nil)
	req.Header.Set("Authorization", "Bearer "+agent)
	res, err := http.DefaultClient.Do(req)
	if err == nil {
		var buf bytes.Buffer
		_, err = buf.ReadFrom(res.Body)
		res.Body.Close()
		if err == nil {
			t.Errorf("a cut body arrived as a whole answer: %d %q", res.StatusCode, buf.String())
		}
	}
	time.Sleep(50 * time.Millisecond)
	if n := storedFiles(t, env, "site", "1.0"); n != 0 {
		t.Errorf("a cut body was stored: %d files", n)
	}
	if _, err := env.Deps.Files.Get(context.Background(), "docs/docs/site/-/1.0/index.html"); err == nil {
		t.Error("a cut body has a stored_file row")
	}
	if _, err := os.Stat(filepath.Join(env.Data, "docs", "docs", "site", "-", "1.0", "index.html")); !os.IsNotExist(err) {
		t.Errorf("a cut body is on the volume: %v", err)
	}
	old.broken.Store("")
	if res, body := send(t, env, "GET", "/artifacts/docs/docs/site/-/1.0/index.html", agent, nil, nil); res.StatusCode != 200 || body != "<h1>old</h1>" {
		t.Errorf("the read after the Java service recovered: %d %q", res.StatusCode, body)
	}
	// A file the version lists and the Java service no longer has.
	old.missing.Store("/artifacts/docs/docs/site/-/1.0/gone.txt")
	if res, body := send(t, env, "GET", "/artifacts/docs/docs/site/-/1.0/gone.txt", agent, nil, nil); res.StatusCode != 404 || body != "the bytes of gone.txt in site@1.0 are not stored" {
		t.Errorf("a listed file the Java service lost: %d %q", res.StatusCode, body)
	}
}

// Many readers of one file that is not here yet: all are served, one copy is kept.
func TestTwoReadersCopyOneFile(t *testing.T) {
	old := newJava(t)
	content := strings.Repeat("0123456789abcdef", 64<<10) // 1 MiB
	old.publish(t, "site", "1.0", map[string]string{"big.txt": content}, nil, javaTime)
	env := start(t, old, nil)
	agent := env.Idp.Agent(t)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if res, body := send(t, env, "GET", "/artifacts/docs/docs/site/-/1.0/big.txt", agent, nil, nil); res.StatusCode != 200 || body != content {
				t.Errorf("reader %d: %d, %d bytes", i, res.StatusCode, len(body))
			}
		}()
	}
	wg.Wait()
	eventually(t, "the copy", func() bool { return storedFiles(t, env, "site", "1.0") == 1 && len(tempEntries(t, env)) == 0 })
	var rows int
	if err := env.Pool.QueryRow(context.Background(), `SELECT count(*) FROM stored_file WHERE repository = 'docs'`).Scan(&rows); err != nil || rows != 1 {
		t.Errorf("stored_file rows: %d %v", rows, err)
	}
	var sites int
	if err := env.Pool.QueryRow(context.Background(), `SELECT count(*) FROM docs_site`).Scan(&sites); err != nil || sites != 1 {
		t.Errorf("docs_site rows: %d %v", sites, err)
	}
}

// A browser session has no bearer: the Java service is asked with the
// service's own bearer, as for every caller.
func TestASessionReadsThroughToTheJavaService(t *testing.T) {
	old := newJava(t)
	old.publish(t, "site", "1.0", map[string]string{"logo.png": "png bytes"}, nil, javaTime)
	env := start(t, old, nil)
	req, _ := http.NewRequest("GET", env.URL+"/artifacts/docs/docs/site/-/1.0/logo.png", nil)
	req.AddCookie(&http.Cookie{Name: "qits-session", Value: testkit.LiveSession})
	res, body := env.Do(t, req)
	if res.StatusCode != 200 || body != "png bytes" || res.Header.Get("Content-Type") != "image/png" {
		t.Fatalf("a session read of a file in the Java store: %d %q", res.StatusCode, body)
	}
	if got := old.lastCredential(); got != "Bearer "+env.Idp.Own(t) {
		t.Errorf("the Java service got the credential %q", got)
	}
	eventually(t, "the copy", func() bool { return storedFiles(t, env, "site", "1.0") == 1 })
}

var _ = fmt.Sprint
