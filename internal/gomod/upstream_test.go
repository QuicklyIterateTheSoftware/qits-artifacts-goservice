package gomod

import (
	"errors"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/contenthash"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
)

// fakeJava is the Java service as the Go module routes see it: a table of
// answers by path, written by hand from java-surface.md, Part 12.
type fakeJava struct {
	mu     sync.Mutex
	docs   map[string]javaDoc
	gets   map[string]int // GET requests by path
	heads  int
	bearer string // the last Authorization header
	// down, when set, is the status of every answer.
	down int
}

type javaDoc struct {
	body        []byte
	contentType string
	etag        string
	// short: the answer declares ten bytes more than it sends.
	short bool
}

func newFakeJava() *fakeJava { return &fakeJava{docs: map[string]javaDoc{}, gets: map[string]int{}} }

func (j *fakeJava) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	j.mu.Lock()
	doc, ok := j.docs[r.URL.Path]
	down := j.down
	j.bearer = r.Header.Get("Authorization")
	if r.Method == http.MethodHead {
		j.heads++
	} else {
		j.gets[r.URL.Path]++
	}
	j.mu.Unlock()
	switch {
	case down != 0:
		http.Error(w, "internal go repository error: IllegalStateException", down)
	case !ok:
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(404)
		_, _ = w.Write([]byte("not found: " + r.URL.Path))
	default:
		w.Header().Set("Content-Type", doc.contentType)
		if doc.etag != "" {
			w.Header().Set("ETag", doc.etag)
		}
		n := len(doc.body)
		if doc.short {
			n += 10
		}
		w.Header().Set("Content-Length", strconv.Itoa(n))
		if r.Method != http.MethodHead {
			_, _ = w.Write(doc.body)
		}
	}
}

func (j *fakeJava) set(path string, doc javaDoc) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.docs[path] = doc
}

func (j *fakeJava) count(path string) int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.gets[path]
}

func (j *fakeJava) total() (n int) {
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, c := range j.gets {
		n += c
	}
	return n + j.heads
}

// javaVersion is one version in the Java store.
type javaVersion struct {
	module, version string
	mod, zip        []byte
	// time is the time of the derived .info. info, when set, is a published .info.
	time, hash string
	info       []byte
}

// derived is the .info the Java service derives.
func (v javaVersion) derived() []byte {
	return []byte(`{"Version":"` + v.version + `","Time":"` + v.time + `"}` + "\n")
}

// add puts a published version into the Java store, with the headers the
// Java service sends: an ETag on stored files, none on a derived .info.
func (j *fakeJava) add(v javaVersion) {
	base := Mount + at(v.module, v.version)
	j.set(base+".mod", javaDoc{body: v.mod, contentType: "text/plain; charset=utf-8", etag: `"` + sha(v.mod) + `"`})
	j.set(base+".zip", javaDoc{body: v.zip, contentType: "application/zip", etag: `"` + sha(v.zip) + `"`})
	if v.info != nil {
		j.set(base+".info", javaDoc{body: v.info, contentType: "application/json", etag: `"` + sha(v.info) + `"`})
	} else {
		j.set(base+".info", javaDoc{body: v.derived(), contentType: "application/json"})
	}
	hash := "null"
	if v.hash != "" {
		hash = `"` + v.hash + `"`
	}
	j.set("/artifacts/content-hashes/go/"+v.module+"/-/"+v.version, javaDoc{contentType: "application/json; charset=utf-8",
		body: []byte(`{"ecosystem":"go","name":"` + v.module + `","version":"` + v.version + `","contentHash":` + hash + `}`)})
}

func (j *fakeJava) setList(module, list string) {
	j.set(Mount+"/go/"+Escape(module)+"/@v/list", javaDoc{body: []byte(list), contentType: "text/plain; charset=utf-8"})
}

func (j *fakeJava) setLatest(module string, info []byte) {
	j.set(Mount+"/go/"+Escape(module)+"/@latest", javaDoc{body: info, contentType: "application/json"})
}

func oldVersion(module, version string) javaVersion {
	return javaVersion{module: module, version: version, mod: goMod(module), zip: moduleZip(module, version), time: "2026-11-28T11:27:01Z"}
}

func TestCopyOnRead(t *testing.T) {
	java := newFakeJava()
	f := start(t, testkit.Options{Java: java})
	m := prefix + "/Old/lib"
	old := oldVersion(m, "v0.20261128.112701")
	old.hash = "v1:sha256:" + "0ddba11"
	java.add(old)
	base := at(m, old.version)

	// The first read copies the whole version and serves it; the answer says so.
	res, body := f.get(base + ".info")
	if res.StatusCode != 200 || body != string(old.derived()) || res.Header.Get(upstream.Header) != "java" ||
		res.Header.Get("ETag") != "" || res.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("the first read: %d %q %v", res.StatusCode, body, res.Header)
	}
	// The service's own bearer goes there, never the caller's.
	if java.bearer != "Bearer "+f.env.Idp.Own(t) || java.bearer == "Bearer "+f.agent {
		t.Errorf("the Java service did not get the service's own bearer: %q", java.bearer)
	}
	asked := java.total()
	// From now on everything is local: the Java service is not asked again.
	for kind, want := range map[string][]byte{"info": old.derived(), "mod": old.mod, "zip": old.zip} {
		res, body := f.get(base + "." + kind)
		if res.StatusCode != 200 || body != string(want) || res.Header.Get(upstream.Header) != "" {
			t.Errorf("the local .%s: %d, %d bytes, upstream %q", kind, res.StatusCode, len(body), res.Header.Get(upstream.Header))
		}
		if kind != "info" && res.Header.Get("ETag") != `"`+sha(want)+`"` {
			t.Errorf("the local .%s: ETag %q", kind, res.Header.Get("ETag"))
		}
	}
	if java.total() != asked {
		t.Errorf("reads of a copied version asked the Java service %d more times", java.total()-asked)
	}
	// The rows: copied files, with the Java time on the zip and the content hash.
	versions, err := ListVersions(t.Context(), f.env.Pool, "go")
	if err != nil || len(versions) != 1 || len(versions[0].Files) != 2 || !versions[0].Published() {
		t.Fatalf("rows after the copy: %+v %v", versions, err)
	}
	for _, file := range versions[0].Files {
		if file.Source != files.SourceUpstream {
			t.Errorf("the copied .%s has source %q", file.Kind, file.Source)
		}
		if file.Kind == KindZip && file.CreatedAt.UTC().Format("2006-01-02T15:04:05Z") != old.time {
			t.Errorf("the copied zip's time: %s", file.CreatedAt)
		}
	}
	// The Java ledger's hash holds for the copied version: another value is a 409.
	res, body = f.put(base+".zip", old.zip, contenthash.Header, "v1:sha256:"+"beef")
	wantError(t, "another content hash than the Java ledger's", res, body, 409, m+"@"+old.version+" already records content hash "+old.hash+"; this upload says v1:sha256:beef")

	// A version with a published .info: its bytes are copied as they are.
	withInfo := oldVersion(m, "v0.20261129.1")
	withInfo.info = []byte(`{"Version":"v0.20261129.1","Time":"2026-11-29T00:00:01Z","Origin":{"VCS":"git"}}`)
	java.add(withInfo)
	res, body = f.send("HEAD", f.env.URL+Mount+at(m, withInfo.version)+".zip", f.agent, nil) // a HEAD copies too
	if res.StatusCode != 200 || body != "" || res.Header.Get("Content-Length") != itoa(len(withInfo.zip)) {
		t.Errorf("HEAD of a version of the Java store: %d %v", res.StatusCode, res.Header)
	}
	res, body = f.get(at(m, withInfo.version) + ".info")
	if res.StatusCode != 200 || body != string(withInfo.info) || res.Header.Get("ETag") != `"`+sha(withInfo.info)+`"` || res.Header.Get(upstream.Header) != "" {
		t.Errorf("a copied published .info: %d %q %v", res.StatusCode, body, res.Header)
	}

	// Absent here and there: this family's own 404.
	res, body = f.get(at(m, "v9.9.9") + ".mod")
	wantError(t, "absent everywhere", res, body, 404, "not found: "+m+"@v9.9.9")
}

func TestListAndLatestAreTheUnion(t *testing.T) {
	java := newFakeJava()
	f := start(t, testkit.Options{Java: java})
	m := prefix + "/union"
	list := func() (int, string) { res, body := f.get("/go/" + m + "/@v/list"); return res.StatusCode, body }
	latest := func() (*http.Response, string) { return f.get("/go/" + m + "/@latest") }

	// Nothing anywhere.
	if status, _ := list(); status != 404 {
		t.Errorf("list of nothing: %d", status)
	}
	if res, _ := latest(); res.StatusCode != 404 {
		t.Errorf("latest of nothing: %d", res.StatusCode)
	}
	// Only the Java store has versions.
	a, b := oldVersion(m, "v0.20261128.112701"), oldVersion(m, "v0.20261204.81632")
	java.add(a)
	java.add(b)
	java.setList(m, a.version+"\n"+b.version+"\n")
	java.setLatest(m, b.derived())
	if status, body := list(); status != 200 || body != a.version+"\n"+b.version+"\n" {
		t.Errorf("list of the Java store: %d %q", status, body)
	}
	res, body := latest()
	if res.StatusCode != 200 || body != string(b.derived()) || res.Header.Get("Content-Type") != "application/json" ||
		res.Header.Get("Cache-Control") != "no-cache" || res.Header.Get(upstream.Header) != "java" {
		t.Errorf("latest of the Java store: %d %q %v", res.StatusCode, body, res.Header)
	}
	// A version between them is published here: the list is the union, in order; the latest is still Java's.
	f.publishVersion(m, "v0.20261201.1")
	if status, body := list(); status != 200 || body != a.version+"\nv0.20261201.1\n"+b.version+"\n" {
		t.Errorf("list of both stores: %d %q", status, body)
	}
	if _, body := latest(); body != string(b.derived()) {
		t.Errorf("latest with a lower local version: %q", body)
	}
	// A version in both stores (copied) is listed once.
	if res, _ := f.get(at(m, a.version) + ".mod"); res.StatusCode != 200 {
		t.Fatalf("copy of %s: %d", a.version, res.StatusCode)
	}
	if _, body := list(); body != a.version+"\nv0.20261201.1\n"+b.version+"\n" {
		t.Errorf("list after a copy: %q", body)
	}
	// A higher version is published here: it is the latest, served from this store.
	f.publishVersion(m, "v0.20261208.1")
	res, body = latest()
	if res.StatusCode != 200 || !strings.HasPrefix(body, `{"Version":"v0.20261208.1","Time":"`) || res.Header.Get(upstream.Header) != "" {
		t.Errorf("latest with a higher local version: %d %q", res.StatusCode, body)
	}
	if status, body := list(); status != 200 || !strings.HasSuffix(body, b.version+"\nv0.20261208.1\n") {
		t.Errorf("list with a higher local version: %d %q", status, body)
	}
	// A local pre-release does not beat the Java store's release, though it is higher.
	f.publishVersion(m, "v0.20261209.1-rc.1")
	if _, body := latest(); !strings.HasPrefix(body, `{"Version":"v0.20261208.1"`) {
		t.Errorf("latest with a higher local pre-release: %q", body)
	}

	// The Java service fails: list and latest answer from this store alone;
	// a module with nothing here is a 502, never a 404.
	java.mu.Lock()
	java.down = 500
	java.mu.Unlock()
	if status, body := list(); status != 200 || strings.Contains(body, b.version) || !strings.Contains(body, "v0.20261208.1\n") {
		t.Errorf("list while the Java service fails: %d %q", status, body)
	}
	f.env.Deps.Upstream.Resume()
	if res, body := latest(); res.StatusCode != 200 || !strings.HasPrefix(body, `{"Version":"v0.20261208.1"`) {
		t.Errorf("latest while the Java service fails: %d %q", res.StatusCode, body)
	}
	f.env.Deps.Upstream.Resume()
	if res, body := f.get("/go/" + prefix + "/elsewhere/@v/list"); res.StatusCode != 502 || body != "the Java artifact service could not answer this request" {
		t.Errorf("list of a module not held here while the Java service fails: %d %q", res.StatusCode, body)
	}
	f.env.Deps.Upstream.Resume()
	// A version that is here is still served; one that is not is a 502, not a 404.
	if res, _ := f.get(at(m, "v0.20261208.1") + ".zip"); res.StatusCode != 200 {
		t.Errorf("a local version while the Java service fails: %d", res.StatusCode)
	}
	if res, _ := f.get(at(m, b.version) + ".zip"); res.StatusCode != 502 {
		t.Errorf("a version of the Java store while it fails: %d", res.StatusCode)
	}
	// A publish cannot tell whether the version exists there: refused.
	if res, _ := f.put(at(m, "v0.20261210.1")+".mod", goMod(m)); res.StatusCode != 502 {
		t.Errorf("a publish while the Java service fails: %d", res.StatusCode)
	}
}

// Only pseudo-versions in the Java store: its list is empty with 200, and
// its @latest names the pseudo-version.
func TestUnionWithPseudoVersions(t *testing.T) {
	java := newFakeJava()
	f := start(t, testkit.Options{Java: java})
	m := prefix + "/pseudo"
	p := oldVersion(m, "v0.0.0-20260101120000-abcdefabcdef")
	java.add(p)
	java.setList(m, "")
	java.setLatest(m, p.derived())
	if res, body := f.get("/go/" + m + "/@v/list"); res.StatusCode != 200 || body != "" {
		t.Errorf("list: %d %q", res.StatusCode, body)
	}
	if _, body := f.get("/go/" + m + "/@latest"); body != string(p.derived()) {
		t.Errorf("latest: %q", body)
	}
	// A local pre-release beats the Java store's pseudo-version.
	f.publishVersion(m, "v0.1.0-rc.1")
	if _, body := f.get("/go/" + m + "/@latest"); !strings.HasPrefix(body, `{"Version":"v0.1.0-rc.1"`) {
		t.Errorf("latest with a local pre-release: %q", body)
	}
}

// A version that lives only in the Java store counts as published.
func TestPublishOverAVersionOfTheJavaStore(t *testing.T) {
	java := newFakeJava()
	f := start(t, testkit.Options{Java: java})
	m := prefix + "/taken"
	old := oldVersion(m, "v1.0.0")
	old.hash = "v1:sha256:" + "aa"
	java.add(old)
	// Other bytes: 403, as for a version of this store.
	res, body := f.put(at(m, "v1.0.0")+".mod", append(goMod(m), "// changed\n"...))
	wantError(t, "another .mod over the Java store's", res, body, 403, "cannot publish over the existing .mod of "+m+"@v1.0.0 — a published version is immutable; publish a new version")
	// The same bytes: success.
	if res, body := f.put(at(m, "v1.0.0")+".zip", old.zip); res.StatusCode != 201 {
		t.Errorf("the same zip as the Java store's: %d %q", res.StatusCode, body)
	}
	// The content hash of the Java store holds too.
	res, body = f.put(at(m, "v1.0.0")+".zip", old.zip, contenthash.Header, "v1:sha256:bb")
	wantError(t, "another content hash", res, body, 409, m+"@v1.0.0 already records content hash v1:sha256:aa; this upload says v1:sha256:bb")
	// A version the Java store does not have is published as usual, and nothing goes upstream.
	before := java.count(Mount + at(m, "v1.1.0") + ".mod")
	f.publishVersion(m, "v1.1.0")
	if java.count(Mount+at(m, "v1.1.0")+".mod") != before {
		t.Error("a publish sent a GET to the Java service")
	}
}

// A broken answer of the Java service leaves nothing behind.
func TestBrokenUpstreamStoresNothing(t *testing.T) {
	java := newFakeJava()
	f := start(t, testkit.Options{Java: java})
	m := prefix + "/broken"
	old := oldVersion(m, "v1.0.0")
	java.add(old)
	zipPath := Mount + at(m, "v1.0.0") + ".zip"
	java.set(zipPath, javaDoc{body: old.zip[:len(old.zip)/2], contentType: "application/zip", short: true})
	for _, kind := range []string{"mod", "zip", "info"} {
		if res, body := f.get(at(m, "v1.0.0") + "." + kind); res.StatusCode != 502 {
			t.Errorf("the .%s of a version with a broken zip: %d %q", kind, res.StatusCode, body)
		}
	}
	if versions, err := ListVersions(t.Context(), f.env.Pool, "go"); err != nil || len(versions) != 0 {
		t.Errorf("a broken copy left rows: %+v %v", versions, err)
	}
	if n, _, err := f.env.Deps.Volume.TreeSize("go"); err != nil && !errors.Is(err, os.ErrNotExist) || n != 0 {
		t.Errorf("a broken copy left %d files (%v)", n, err)
	}
	// A zip that is not the version's zip is not stored either.
	java.set(zipPath, javaDoc{body: []byte("no zip"), contentType: "application/zip"})
	if res, _ := f.get(at(m, "v1.0.0") + ".mod"); res.StatusCode != 502 {
		t.Errorf("a version whose zip is no zip: %d", res.StatusCode)
	}
	// Once the Java service answers well, the copy works.
	java.add(old)
	if res, body := f.get(at(m, "v1.0.0") + ".zip"); res.StatusCode != 200 || body != string(old.zip) {
		t.Errorf("the copy after the repair: %d", res.StatusCode)
	}
}

// Two reads of one uncopied version at the same moment both succeed.
func TestConcurrentCopies(t *testing.T) {
	java := newFakeJava()
	f := start(t, testkit.Options{Java: java})
	m := prefix + "/twice"
	old := oldVersion(m, "v1.0.0")
	java.add(old)
	var wg sync.WaitGroup
	status := make([]int, 8)
	for i := range status {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, body := f.get(at(m, "v1.0.0") + ".zip")
			if status[i] = res.StatusCode; body != string(old.zip) {
				status[i] = -1
			}
		}()
	}
	wg.Wait()
	for i, s := range status {
		if s != 200 {
			t.Errorf("read %d: %d", i, s)
		}
	}
}
