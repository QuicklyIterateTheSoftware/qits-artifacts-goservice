package npm

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/contenthash"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
)

// javaService stands in for the Java service. It is this package's own
// registry on a second database and volume (the golden masters show that it
// answers as the Java service does), without the gate, plus the content-hash
// read. A test can make it fail.
type javaService struct {
	t        testing.TB
	registry *registry
	deps     *app.Deps

	mu       sync.Mutex
	gets     map[string]int // GET and HEAD requests by "METHOD path"
	lastCred string
	// status, when set, is answered to every request.
	status atomic.Int32
	// shortTarballs: a tarball GET announces its length and sends less.
	shortTarballs atomic.Bool
	// canned answers a path with a fixed body.
	canned map[string]string
}

func newJava(t testing.TB) *javaService {
	t.Helper()
	pool, volume := testkit.Database(t), testkit.Volume(t)
	if _, err := store.New(pool).EnsureRepository(t.Context(), store.EnsureRepositoryParams{Name: "npm", Type: "NPM_PACKAGES"}); err != nil {
		t.Fatal(err)
	}
	d := &app.Deps{
		Config: testkit.Config(volume.Root()), DB: pool, Volume: volume, Files: &files.Files{Volume: volume, DB: pool},
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	return &javaService{t: t, registry: &registry{d}, deps: d, gets: map[string]int{}, canned: map[string]string{}}
}

func (j *javaService) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.EscapedPath()
	j.mu.Lock()
	j.gets[r.Method+" "+path]++
	j.lastCred = r.Header.Get("Authorization")
	canned, isCanned := j.canned[path]
	j.mu.Unlock()
	if r.Method != "GET" && r.Method != "HEAD" {
		j.t.Errorf("a %s went to the Java service: %s", r.Method, path)
	}
	if status := j.status.Load(); status != 0 {
		http.Error(w, "the java service is unwell", int(status))
		return
	}
	if isCanned {
		w.Header().Set("Content-Type", jsonType)
		_, _ = io.WriteString(w, canned)
		return
	}
	if rest, ok := strings.CutPrefix(path, "/artifacts/content-hashes/npm/"); ok {
		name, version, _ := strings.Cut(rest, "/-/")
		exists, _ := hashRegistry{}.Has(r.Context(), j.deps, name, version)
		hash, _, _ := contenthash.Lookup(r.Context(), j.deps.DB, "npm", "npm", name, version)
		if !exists {
			http.Error(w, "no such version: npm "+name+"@"+version, 404)
			return
		}
		value := "null"
		if hash != "" {
			value = `"` + hash + `"`
		}
		w.Header().Set("Content-Type", jsonType)
		_, _ = io.WriteString(w, `{"ecosystem":"npm","name":"`+name+`","version":"`+version+`","contentHash":`+value+`}`)
		return
	}
	if j.shortTarballs.Load() && r.Method == "GET" && strings.HasSuffix(path, ".tgz") {
		w.Header().Set("Content-Length", "2071")
		_, _ = io.WriteString(w, "only a part")
		return
	}
	j.registry.ServeHTTP(w, r)
}

func (j *javaService) count(key string) int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.gets[key]
}

// publish stores a version in the Java service.
func (j *javaService) publish(d publishDoc, headers ...string) {
	j.t.Helper()
	req := httptest.NewRequest("PUT", Mount+"/npm/"+encoded(d.name), strings.NewReader(d.String()))
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	j.registry.ServeHTTP(w, req)
	if w.Code != 201 {
		j.t.Fatalf("seeding the Java service with %s@%s: %d %s", d.name, d.version, w.Code, w.Body)
	}
}

func (j *javaService) tag(name, tag, version string) {
	j.t.Helper()
	req := httptest.NewRequest("PUT", Mount+"/npm/-/package/"+encoded(name)+"/dist-tags/"+tag, strings.NewReader(version))
	w := httptest.NewRecorder()
	j.registry.ServeHTTP(w, req)
	if w.Code != 200 {
		j.t.Fatalf("tagging in the Java service: %d %s", w.Code, w.Body)
	}
}

// waitForVersion waits until a version has a row here. (A copy is committed
// after the last byte went to the client.)
func waitForVersion(t testing.TB, env *testkit.Env, name, version string) Version {
	t.Helper()
	for range 300 {
		versions, err := Versions(t.Context(), env.Pool, "npm", name)
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range versions {
			if v.Version == version {
				return v
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s@%s was not stored", name, version)
	return Version{}
}

// A package during the migration: the union of both stores.
func TestUpstreamUnionAndCopyOnRead(t *testing.T) {
	java := newJava(t)
	const name = "@qits/moving"
	oldest, old := doc(name, "1.0.0"), doc(name, "1.1.0")
	old.extra = `"dependencies":{"left-pad":"^1.0.0"}`
	java.publish(oldest, ContentHashHeader, "v1:sha256:0a")
	java.publish(old)
	java.tag(name, "main", "1.1.0")
	java.publish(doc("java-only", "0.1.0"))

	c := newClient(t, start(t, java, nil))
	ctx := t.Context()

	// A package that only the Java service has: the same document as there,
	// with this service's host in the tarball URLs.
	res, body := c.get("/npm/java-only")
	javaBody := httptest.NewRecorder()
	javaReq := httptest.NewRequest("GET", Mount+"/npm/java-only", nil)
	javaReq.Host = strings.TrimPrefix(c.env.URL, "http://")
	java.registry.ServeHTTP(javaBody, javaReq)
	if res.StatusCode != 200 || body != javaBody.Body.String() || res.Header.Get(upstream.Header) != "java" {
		t.Errorf("a Java-only packument:\n got %s\nwant %s", body, javaBody.Body)
	}
	// The service's own bearer goes there, never the caller's.
	if java.lastCred != "Bearer "+c.env.Idp.Own(t) || java.lastCred == "Bearer "+c.any {
		t.Errorf("the Java service did not get the service's own bearer: %q", java.lastCred)
	}
	if _, body := c.get("/npm/-/package/java-only/dist-tags"); body != `{"latest":"0.1.0"}` {
		t.Errorf("Java-only dist-tags: %s", body)
	}

	// A publish here joins the Java versions: latest moves here, main stays.
	newest := doc(name, "2.0.0")
	c.mustPublish(newest)
	p := c.packumentOf(name)
	if keysOf(at(p, "versions")) != "1.0.0,1.1.0,2.0.0" || at(p, "dist-tags").compact() != `{"latest":"2.0.0","main":"1.1.0"}` {
		t.Fatalf("the union: %s", p.compact())
	}
	for _, v := range []string{"1.0.0", "1.1.0", "2.0.0"} {
		want := c.env.URL + Mount + "/npm/@qits/moving/-/moving-" + v + ".tgz"
		if got := at(p, "versions", v, "dist", "tarball").s; got != want {
			t.Errorf("tarball url of %s: %q", v, got)
		}
	}
	if at(p, "versions", "1.1.0", "dist", "integrity").s != integrityOfBytes(old.tarball) || at(p, "versions", "1.1.0", "dependencies").compact() != `{"left-pad":"^1.0.0"}` {
		t.Errorf("the Java version in the union: %s", at(p, "versions", "1.1.0").compact())
	}
	if v, _ := Versions(ctx, c.env.Pool, "npm", name); len(v) != 1 {
		t.Errorf("a packument read stored versions: %+v", v)
	}

	// A HEAD of a tarball that is only there: found, and nothing is copied.
	tarball := "/npm/@qits/moving/-/moving-1.1.0.tgz"
	if res := c.head(tarball); res.StatusCode != 200 || res.Header.Get("Content-Length") != "2071" || res.Header.Get(upstream.Header) != "java" {
		t.Errorf("HEAD of a Java tarball: %d %v", res.StatusCode, res.Header)
	}
	if v, _ := Versions(ctx, c.env.Pool, "npm", name); len(v) != 1 {
		t.Errorf("a HEAD stored a version: %+v", v)
	}
	// A GET copies it: served from the Java service, then stored.
	res, body = c.get(tarball)
	if res.StatusCode != 200 || body != string(old.tarball) || res.Header.Get(upstream.Header) != "java" ||
		res.Header.Get("X-Npm-Integrity") != integrityOfBytes(old.tarball) || res.Header.Get("Cache-Control") == "" {
		t.Fatalf("copy on read: %d %v", res.StatusCode, res.Header)
	}
	copied := waitForVersion(t, c.env, name, "1.1.0")
	if copied.Source != "upstream" || copied.PublishedBy != "" || copied.Integrity != integrityOfBytes(old.tarball) ||
		copied.Shasum != shasumOf(old.tarball) || copied.SizeBytes != int64(len(old.tarball)) {
		t.Errorf("the copied version: %+v", copied)
	}
	if _, err := os.Stat(filepath.Join(c.env.Data, "npm/npm/@qits/moving/-/moving-1.1.0.tgz")); err != nil {
		t.Errorf("the copied tarball is not on the volume: %v", err)
	}
	// The manifest came with it (the keep closure reads its dependencies),
	// and the Java tag that names the version.
	manifest, _ := Manifest(ctx, c.env.Pool, "npm", name, "1.1.0")
	if !strings.Contains(string(manifest), `"dependencies":{"left-pad":"^1.0.0"}`) {
		t.Errorf("the copied manifest: %s", manifest)
	}
	if tags, _ := DistTags(ctx, c.env.Pool, "npm", name); len(tags) != 2 || tags[0].Tag != "latest" || tags[0].Version != "2.0.0" || tags[1].Tag != "main" || tags[1].Version != "1.1.0" {
		t.Errorf("tags after the copy: %+v", tags)
	}
	// The second read is local.
	before := java.count("GET " + Mount + tarball)
	res, body = c.get(tarball)
	if res.StatusCode != 200 || body != string(old.tarball) || res.Header.Get(upstream.Header) != "" || java.count("GET "+Mount+tarball) != before || before != 1 {
		t.Errorf("the second read: %d upstream=%q, Java GETs %d -> %d", res.StatusCode, res.Header.Get(upstream.Header), before, java.count("GET "+Mount+tarball))
	}
	// The union is the same document as before the copy.
	if again := c.packumentOf(name); again.compact() != p.compact() {
		t.Errorf("the packument changed with the copy:\n was %s\n now %s", p.compact(), again.compact())
	}

	// The content hash of the Java service comes with a copy.
	if res, _ := c.get("/npm/@qits/moving/-/moving-1.0.0.tgz"); res.StatusCode != 200 {
		t.Fatalf("copy of 1.0.0: %d", res.StatusCode)
	}
	waitForVersion(t, c.env, name, "1.0.0")
	hash := ""
	for range 100 { // the hash is recorded after the copy commits
		if hash, _, _ = contenthash.Lookup(ctx, c.env.Pool, "npm", "npm", name, "1.0.0"); hash != "" {
			break
		}
		waitABit()
	}
	if hash != "v1:sha256:0a" {
		t.Errorf("the copied content hash: %q", hash)
	}

	// With everything copied, the local store alone gives the same bytes:
	// the document is byte-exact when the upstream is switched off.
	h := &registry{c.env.Deps}
	pkg, _ := parsePackage(name)
	local, err := h.load(ctx, "npm", pkg, nil)
	if err != nil || local.java {
		t.Fatal(err)
	}
	base := c.env.URL + Mount + "/npm"
	if alone := string(packumentJSON(pkg, local, base)); alone != p.compact() {
		t.Errorf("local alone differs from the union:\n alone %s\n union %s", alone, p.compact())
	}

	// Absent here and there.
	if res, body := c.get("/npm/nowhere"); res.StatusCode != 404 || errorOf(t, res, body) != "no such package: nowhere" {
		t.Errorf("absent everywhere: %d %s", res.StatusCode, body)
	}
	if res, body := c.get("/npm/@qits/moving/-/moving-9.9.9.tgz"); res.StatusCode != 404 || errorOf(t, res, body) != "no such version: @qits/moving@9.9.9" {
		t.Errorf("a version absent everywhere: %d %s", res.StatusCode, body)
	}
}

// Presence and immutability ask the Java service on a local miss.
func TestUpstreamCountsForWrites(t *testing.T) {
	java := newJava(t)
	const name = "held"
	java.publish(doc(name, "1.0.0"))
	java.publish(doc(name, "1.5.0"))
	java.publish(doc(name, "1.2.0").tagged("main"))
	c := newClient(t, start(t, java, nil))
	ctx := t.Context()

	// A version that lives only in the Java store is published: 403, also
	// with the same bytes.
	want := "cannot publish over the existing held@1.0.0" + immutableSentence
	for _, d := range []publishDoc{doc(name, "1.0.0"), doc(name, "1.0.0").with([]byte("other"))} {
		if res, body := c.publish(d); res.StatusCode != 403 || errorOf(t, res, body) != want {
			t.Errorf("a publish over a Java version: %d %s", res.StatusCode, body)
		}
	}
	// The Java latest counts for the forward rule.
	res, body := c.publish(doc(name, "1.4.0"))
	if res.StatusCode != 403 || !strings.HasPrefix(errorOf(t, res, body), "cannot move the latest dist-tag of held back from 1.5.0 to 1.4.0") {
		t.Errorf("a publish below the Java latest: %d %s", res.StatusCode, body)
	}
	if res, body := c.putTag(name, "latest", `"1.2.0"`); res.StatusCode != 403 || !strings.HasPrefix(errorOf(t, res, body), "cannot move the latest dist-tag of held back from 1.5.0 to 1.2.0") {
		t.Errorf("latest back below the Java latest: %d %s", res.StatusCode, body)
	}
	if v, _ := Versions(ctx, c.env.Pool, "npm", name); len(v) != 1 || v[0].Version != "1.2.0" {
		// 1.2.0 was copied for the refused tag move; nothing else is here.
		t.Errorf("after refused writes: %+v", v)
	}
	assertNoTemp(t, c.env)

	// A dist-tag onto a Java-only version: the version is copied first, so
	// the tag never names a version this store lacks.
	res, body = c.putTag(name, "stable", `"1.0.0"`)
	if res.StatusCode != 200 || body != `{"latest":"1.5.0","main":"1.2.0","stable":"1.0.0"}` {
		t.Fatalf("a tag onto a Java version: %d %s", res.StatusCode, body)
	}
	if v := waitForVersion(t, c.env, name, "1.0.0"); v.Source != "upstream" {
		t.Errorf("the tagged version: %+v", v)
	}
	if res, body := c.putTag(name, "stable", `"7.7.7"`); res.StatusCode != 404 || !strings.HasPrefix(errorOf(t, res, body), "cannot point the stable dist-tag at held@7.7.7") {
		t.Errorf("a tag onto a version that is nowhere: %d %s", res.StatusCode, body)
	}
	// A higher version is a normal publish.
	c.mustPublish(doc(name, "2.0.0"))
	if _, body := c.get("/npm/-/package/held/dist-tags"); body != `{"latest":"2.0.0","main":"1.2.0","stable":"1.0.0"}` {
		t.Errorf("tags after the publish: %s", body)
	}

	// A version deleted here stays deleted, though the Java service has it:
	// hidden in the packument, a 404 as a tarball, not copied again, and
	// publishable only with the bytes it had.
	if _, err := DeleteDistTag(ctx, c.env.Deps, "npm", name, "stable"); err != nil {
		t.Fatal(err)
	}
	if err := Delete(ctx, c.env.Deps, "npm", name, "1.0.0"); err != nil {
		t.Fatal(err)
	}
	if got := keysOf(at(c.packumentOf(name), "versions")); got != "1.2.0,1.5.0,2.0.0" {
		t.Errorf("versions after the delete: %s", got)
	}
	gets := java.count("GET " + Mount + "/npm/held/-/held-1.0.0.tgz")
	if res, _ := c.get("/npm/held/-/held-1.0.0.tgz"); res.StatusCode != 404 || java.count("GET "+Mount+"/npm/held/-/held-1.0.0.tgz") != gets {
		t.Errorf("a deleted version was read from the Java service: %d", res.StatusCode)
	}
	if res := c.head("/npm/held/-/held-1.0.0.tgz"); res.StatusCode != 404 {
		t.Errorf("HEAD of a deleted version: %d", res.StatusCode)
	}
	if res, _ := c.putTag(name, "stable", `"1.0.0"`); res.StatusCode != 404 {
		t.Errorf("a tag onto a deleted version: %d", res.StatusCode)
	}
	if res, _ := c.publish(doc(name, "1.0.0").with([]byte("other")).tagged("x")); res.StatusCode != 403 {
		t.Errorf("other bytes over the tombstone: %d", res.StatusCode)
	}
	c.mustPublish(doc(name, "1.0.0").tagged("x"))
}

// When the Java service does not answer, nothing is treated as absent.
func TestUpstreamFailsClosed(t *testing.T) {
	java := newJava(t)
	java.publish(doc("frail", "1.0.0"))
	c := newClient(t, start(t, java, nil))
	c.mustPublish(doc("frail", "2.0.0"))

	java.status.Store(500)
	for _, path := range []string{"/npm/frail/-/frail-1.0.0.tgz", "/npm/unknown"} {
		res, body := c.get(path)
		if res.StatusCode != 502 || !strings.HasPrefix(errorOf(t, res, body), "the Java artifact service could not answer, so ") {
			t.Errorf("%s with the Java service down: %d %s", path, res.StatusCode, body)
		}
	}
	// A package held here: this store's versions alone.
	for _, path := range []string{"/npm/frail", "/npm/-/package/frail/dist-tags"} {
		if res, body := c.get(path); res.StatusCode != 200 || strings.Contains(body, "1.0.0") {
			t.Errorf("%s with the Java service down: %d %s", path, res.StatusCode, body)
		}
	}
	// What is here is still served; a publish and a tag move are refused.
	if res, _ := c.get("/npm/frail/-/frail-2.0.0.tgz"); res.StatusCode != 200 {
		t.Errorf("a local tarball with the Java service down: %d", res.StatusCode)
	}
	if res, body := c.publish(doc("frail", "3.0.0")); res.StatusCode != 502 || !strings.Contains(errorOf(t, res, body), "nothing was published") {
		t.Errorf("a publish with the Java service down: %d %s", res.StatusCode, body)
	}
	if res, _ := c.putTag("frail", "x", `"2.0.0"`); res.StatusCode != 502 {
		t.Errorf("a tag move with the Java service down: %d", res.StatusCode)
	}
	// A refusal of the Java service keeps its status, where this store
	// cannot answer alone.
	java.status.Store(403)
	c.env.Deps.Upstream.Resume()
	if res, body := c.get("/npm/unknown"); res.StatusCode != 403 || !strings.HasPrefix(errorOf(t, res, body), "the Java artifact service answered 403") {
		t.Errorf("a 403 of the Java service: %d %s", res.StatusCode, body)
	}
	java.status.Store(0)
	if v, _ := Versions(t.Context(), c.env.Pool, "npm", "frail"); len(v) != 1 {
		t.Errorf("versions after the failures: %+v", v)
	}

	// A tarball whose body breaks: the client sees a failed transfer and
	// nothing is stored.
	java.shortTarballs.Store(true)
	req, _ := http.NewRequest("GET", c.env.URL+Mount+"/npm/frail/-/frail-1.0.0.tgz", nil)
	req.Header.Set("Authorization", "Bearer "+c.any)
	res, err := http.DefaultClient.Do(req)
	if err == nil {
		_, err = io.ReadAll(res.Body)
		res.Body.Close()
	}
	if err == nil {
		t.Error("a broken Java tarball looked complete to the client")
	}
	if res, _ := c.putTag("frail", "x", `"1.0.0"`); res.StatusCode != 502 {
		t.Errorf("a tag onto a version whose copy breaks: %d", res.StatusCode)
	}
	time.Sleep(50 * time.Millisecond)
	if v, _ := Versions(t.Context(), c.env.Pool, "npm", "frail"); len(v) != 1 {
		t.Errorf("a broken body was stored: %+v", v)
	}
	if _, err := os.Stat(filepath.Join(c.env.Data, "npm/npm/frail/-/frail-1.0.0.tgz")); !os.IsNotExist(err) {
		t.Errorf("a broken body is on the volume: %v", err)
	}
	assertNoTemp(t, c.env)

	// A packument that is not a JSON object is a 502 too.
	java.mu.Lock()
	java.canned[Mount+"/npm/odd"] = `["not","an","object"]`
	java.mu.Unlock()
	if res, _ := c.get("/npm/odd"); res.StatusCode != 502 {
		t.Errorf("a Java packument that is no object: %d", res.StatusCode)
	}
}

// A Java packument goes through as it is written there: key order, number
// text and the keys this service does not know.
func TestUpstreamPackumentIsKeptAsWritten(t *testing.T) {
	java := newJava(t)
	java.canned[Mount+"/npm/asis"] = `{"_id":"asis","name":"asis","dist-tags":{"zeta":"1.0.0","alpha":"0.9.0","gone":"0.0.1"},"versions":{` +
		`"1.0.0":{"zz":1.10,"name":"asis","big":123456789012345678901234567890,"dist":{"fileCount":3,"tarball":"http://java.internal:8080/artifacts/npm/npm/asis/-/asis-1.0.0.tgz","shasum":"aa","integrity":"sha512-bb"},"version":"1.0.0"},` +
		`"0.9.0":{"name":"asis","version":"0.9.0","dist":{"tarball":"x","shasum":"cc","integrity":"sha512-dd"}}}}`
	c := newClient(t, start(t, java, nil))
	_, body := c.get("/npm/asis")
	base := c.env.URL + Mount + "/npm/asis/-/asis-"
	// Versions and tags in byte order; a tag that names no version is left out.
	want := `{"_id":"asis","name":"asis","dist-tags":{"alpha":"0.9.0","zeta":"1.0.0"},"versions":{` +
		`"0.9.0":{"name":"asis","version":"0.9.0","dist":{"tarball":"` + base + `0.9.0.tgz","shasum":"cc","integrity":"sha512-dd"}},` +
		`"1.0.0":{"zz":1.10,"name":"asis","big":123456789012345678901234567890,"dist":{"fileCount":3,"tarball":"` + base + `1.0.0.tgz","shasum":"aa","integrity":"sha512-bb"},"version":"1.0.0"}}}`
	if body != want {
		t.Errorf("the Java packument through this service:\n got %s\nwant %s", body, want)
	}
}

func assertNoTemp(t testing.TB, env *testkit.Env) {
	t.Helper()
	if entries, _ := os.ReadDir(filepath.Join(env.Data, ".tmp")); len(entries) != 0 {
		t.Errorf("temp files stayed: %v", entries)
	}
}
