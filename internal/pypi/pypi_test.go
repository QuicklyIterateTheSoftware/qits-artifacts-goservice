package pypi_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/config"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/families"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/pypi"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const jsonType = "application/vnd.pypi.simple.v1+json"

func sum(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// lockedBuffer is a log that handlers write while the test reads.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// fakePyPI is pypi.org below /simple and files.pythonhosted.org below /packages.
type fakePyPI struct {
	*httptest.Server
	mu    sync.Mutex
	pages map[string]string // project -> JSON
	files map[string]string // path below /packages/ -> body
	down  bool
	asked []string // method, path and status of every request
	// hold, when set, keeps every page until it is closed.
	hold chan struct{}
}

const hexDir = "ab/cd/0123456789abcdef0123456789abcdef0123456789abcdef0123456789ab/"

func (f *fakePyPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	page, isPage := f.pages[strings.Trim(strings.TrimPrefix(r.URL.Path, "/simple"), "/")]
	file, isFile := f.files[strings.TrimPrefix(r.URL.Path, "/packages/")]
	down, hold := f.down, f.hold
	f.mu.Unlock()
	status, body := http.StatusOK, ""
	switch {
	case r.Header.Get("Authorization") != "":
		status = http.StatusTeapot // the caller's credential must stay here
	case down:
		status = http.StatusServiceUnavailable
	case isPage && r.Header.Get("Accept") == jsonType:
		if hold != nil {
			<-hold
		}
		etag := `"` + sum(page) + `"`
		w.Header().Set("ETag", etag)
		if body = page; r.Header.Get("If-None-Match") == etag {
			status, body = http.StatusNotModified, ""
		}
	case isFile:
		body = file
	default:
		status = http.StatusNotFound
	}
	f.mu.Lock()
	f.asked = append(f.asked, fmt.Sprint(r.Method, " ", r.URL.Path, " ", status))
	f.mu.Unlock()
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

func (f *fakePyPI) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

// requests returns what was asked since the last call.
func (f *fakePyPI) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	asked := f.asked
	f.asked = nil
	return asked
}

type world struct {
	*testkit.Env
	up    *fakePyPI
	agent string
	now   *atomic.Int64
	log   *lockedBuffer
}

const wheel, wheelMeta, sdist = "the wheel", "Name: Tiny-Pkg", "the sdist"

// start serves a cache in front of a fake PyPI with one project, tiny-pkg.
func start(t *testing.T, change ...func(*config.Config)) *world {
	t.Helper()
	up := &fakePyPI{files: map[string]string{
		hexDir + "tiny_pkg-1.0-py3-none-any.whl":          wheel,
		hexDir + "tiny_pkg-1.0-py3-none-any.whl.metadata": wheelMeta,
		hexDir + "tiny_pkg-0.9.tar.gz":                    sdist,
	}}
	up.Server = httptest.NewServer(up)
	t.Cleanup(up.Close)
	up.pages = map[string]string{"tiny-pkg": page(
		`{"filename":"tiny_pkg-1.0-py3-none-any.whl","url":"`+up.URL+`/packages/`+hexDir+`tiny_pkg-1.0-py3-none-any.whl",
		  "hashes":{"sha256":"`+sum(wheel)+`","md5":"x"},"requires-python":">=3.8","size":`+fmt.Sprint(len(wheel))+`,"upload-time":"2024-01-02T03:04:05.000000Z",
		  "yanked":false,"core-metadata":{"sha256":"`+sum(wheelMeta)+`"},"provenance":"https://pypi.org/integrity/x"}`,
		`{"filename":"tiny_pkg-0.9.tar.gz","url":"`+up.URL+`/packages/`+hexDir+`tiny_pkg-0.9.tar.gz",
		  "hashes":{"sha256":"`+sum(sdist)+`"},"requires-python":null,"yanked":"broken <b>\"build\"</b>","core-metadata":false}`,
	)}
	w := &world{up: up, now: &atomic.Int64{}, log: &lockedBuffer{}}
	w.now.Store(time.Now().Unix())
	w.Env = testkit.Start(t, testkit.Options{
		Families: families.All(),
		Now:      func() time.Time { return time.Unix(w.now.Load(), 0) },
		Config: func(c *config.Config) {
			c.Mirror.PyPIUpstream = up.URL + "/simple"
			c.Mirror.PyPIFilesUpstream = up.URL + "/packages"
			for _, f := range change {
				f(c)
			}
		},
	})
	w.Deps.Log = slog.New(slog.NewTextHandler(w.log, nil))
	w.agent = w.Idp.Agent(t)
	return w
}

func page(files ...string) string {
	return `{"meta":{"api-version":"1.4","_last-serial":7},"name":"tiny-pkg","files":[` + strings.Join(files, ",") + `],"versions":["0.9","1.0"],"alternate-locations":[]}`
}

func (w *world) get(t testing.TB, method, path string, header ...string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, w.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+w.agent)
	for i := 0; i < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	return w.Do(t, req)
}

func (w *world) ok(t testing.TB, path string, header ...string) string {
	t.Helper()
	res, body := w.get(t, "GET", path, header...)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: %d %s\n%s", path, res.StatusCode, body, w.log)
	}
	return body
}

// store reads the file at path and waits until it is stored: the client gets
// the last byte before that.
func (w *world) store(t *testing.T, path string) {
	t.Helper()
	w.ok(t, path)
	file := strings.TrimPrefix(path, "/artifacts/")
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if _, err := w.Deps.Files.Get(context.Background(), file); err == nil {
			return
		} else if time.Now().After(end) {
			t.Fatalf("%s: %v", file, err)
		}
	}
}

const (
	root      = "/artifacts/pypi/pypi/"
	project   = root + "simple/tiny-pkg/"
	wheelPath = root + "files/" + hexDir + "tiny_pkg-1.0-py3-none-any.whl"
	sdistPath = root + "files/" + hexDir + "tiny_pkg-0.9.tar.gz"
)

func TestTheProjectPageAsJSON(t *testing.T) {
	w := start(t)
	// What pip sends.
	res, body := w.get(t, "GET", project, "Accept", jsonType+", application/vnd.pypi.simple.v1+html; q=0.1, text/html; q=0.01")
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != jsonType {
		t.Fatalf("%d %q", res.StatusCode, res.Header.Get("Content-Type"))
	}
	want := `{"meta":{"api-version":"1.1"},"name":"tiny-pkg","files":[
	 {"filename":"tiny_pkg-1.0-py3-none-any.whl","url":"../../files/` + hexDir + `tiny_pkg-1.0-py3-none-any.whl","hashes":{"sha256":"` + sum(wheel) + `"},
	  "requires-python":">=3.8","size":9,"upload-time":"2024-01-02T03:04:05.000000Z","yanked":false,"core-metadata":{"sha256":"` + sum(wheelMeta) + `"}},
	 {"filename":"tiny_pkg-0.9.tar.gz","url":"../../files/` + hexDir + `tiny_pkg-0.9.tar.gz","hashes":{"sha256":"` + sum(sdist) + `"},"yanked":"broken <b>\"build\"</b>"}
	],"versions":["0.9","1.0"]}`
	if got := compact(t, body); got != compact(t, want) {
		t.Errorf("got  %s\nwant %s", got, compact(t, want))
	}
	if res, body := w.get(t, "HEAD", project); res.StatusCode != 200 || body != "" {
		t.Errorf("HEAD: %d %q", res.StatusCode, body)
	}
}

func compact(t *testing.T, s string) string {
	t.Helper()
	var b bytes.Buffer
	if err := json.Compact(&b, []byte(s)); err != nil {
		t.Fatalf("%v: %s", err, s)
	}
	return b.String()
}

func TestTheProjectPageAsHTML(t *testing.T) {
	w := start(t)
	for _, accept := range []string{"*/*", "text/html", jsonType + ";q=0, text/html"} {
		res, body := w.get(t, "GET", project, "Accept", accept)
		if res.StatusCode != 200 || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/html") {
			t.Fatalf("%s: %d %q", accept, res.StatusCode, res.Header.Get("Content-Type"))
		}
		for _, want := range []string{
			`<a href="../../files/` + hexDir + `tiny_pkg-1.0-py3-none-any.whl#sha256=` + sum(wheel) + `" data-requires-python="&gt;=3.8" data-core-metadata="sha256=` + sum(wheelMeta) + `">tiny_pkg-1.0-py3-none-any.whl</a>`,
			`<a href="../../files/` + hexDir + `tiny_pkg-0.9.tar.gz#sha256=` + sum(sdist) + `" data-yanked="broken &lt;b&gt;&#34;build&#34;&lt;/b&gt;">`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("%s: no %s in\n%s", accept, want, body)
			}
		}
	}
}

// The file URLs resolve to a file directly and behind the node mirror, which
// serves this service below a prefix.
func TestTheFileURLsWorkDirectlyAndBehindAPrefix(t *testing.T) {
	w := start(t)
	const prefix = "/artifacts/registry"
	front := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		path, ok := strings.CutPrefix(r.URL.Path, prefix)
		if !ok {
			http.Error(rw, "outside the prefix", http.StatusBadGateway)
			return
		}
		res, body := w.get(t, r.Method, path, "Accept", r.Header.Get("Accept"))
		if to := res.Header.Get("Location"); to != "" {
			rw.Header().Set("Location", to)
		}
		rw.WriteHeader(res.StatusCode)
		_, _ = io.WriteString(rw, body)
	}))
	defer front.Close()

	href := regexp.MustCompile(`href="([^"#]*whl)#`)
	for _, base := range []string{w.URL, front.URL + prefix} {
		// Another spelling: the redirect must keep the prefix too.
		res, body := fetch(t, base+root+"simple/Tiny.Pkg/", w.agent)
		if res.StatusCode != 200 {
			t.Fatalf("%s: %d", base, res.StatusCode)
		}
		to, err := res.Request.URL.Parse(href.FindStringSubmatch(body)[1])
		if err != nil {
			t.Fatal(err)
		}
		if got := to.String(); got != base+wheelPath {
			t.Errorf("the URL is %s, want %s", got, base+wheelPath)
		}
		if res, body := fetch(t, to.String(), w.agent); res.StatusCode != 200 || body != wheel {
			t.Errorf("%s: %d %q", to, res.StatusCode, body)
		}
	}
}

// fetch follows redirects.
func fetch(t *testing.T, url, bearer string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest("GET", url, nil)
	req.Header.Set("Authorization", "Bearer "+bearer)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	return res, string(body)
}

func TestOtherSpellingsAreRedirected(t *testing.T) {
	w := start(t)
	for path, want := range map[string]string{
		"simple/Tiny_Pkg/": "../tiny-pkg/",
		"simple/tiny--pkg": "tiny-pkg/",
		"simple/tiny-pkg":  "tiny-pkg/",
	} {
		res, _ := w.get(t, "GET", root+path)
		if res.StatusCode != 301 || res.Header.Get("Location") != want {
			t.Errorf("%s: %d %q, want %q", path, res.StatusCode, res.Header.Get("Location"), want)
		}
	}
	if asked := w.up.requests(); len(asked) != 0 {
		t.Errorf("a redirect asked the upstream: %v", asked)
	}
}

func TestFilesAreCheckedAndCached(t *testing.T) {
	w := start(t)
	if res, _ := w.get(t, "GET", wheelPath); res.StatusCode != 404 {
		t.Fatalf("a file before its index: %d", res.StatusCode)
	}
	w.ok(t, project)
	w.up.requests()
	for path, want := range map[string]string{wheelPath: wheel, wheelPath + ".metadata": wheelMeta, sdistPath: sdist} {
		if res, body := w.get(t, "HEAD", path); res.StatusCode != 200 || body != "" || res.Header.Get("ETag") != `"`+sum(want)+`"` {
			t.Errorf("HEAD %s: %d %q", path, res.StatusCode, res.Header.Get("ETag"))
		}
		if asked := w.up.requests(); len(asked) != 0 {
			t.Errorf("a HEAD asked the upstream: %v", asked)
		}
		w.store(t, path)
		if asked := w.up.requests(); len(asked) != 1 {
			t.Errorf("%s: the upstream was asked %v, want once", path, asked)
		}
		w.up.set(func() { w.up.down = true })
		if body := w.ok(t, path); body != want {
			t.Errorf("%s with the upstream down: %q", path, body)
		}
		w.up.set(func() { w.up.down = false })
		w.up.requests()
		if res, _ := w.get(t, "GET", path, "If-None-Match", `"`+sum(want)+`"`); res.StatusCode != 304 {
			t.Errorf("If-None-Match: %d", res.StatusCode)
		}
		if res, _ := w.get(t, "HEAD", path); res.ContentLength != int64(len(want)) {
			t.Errorf("HEAD of a stored file: length %d", res.ContentLength)
		}
	}
	// The sdist has no .metadata upstream.
	if res, _ := w.get(t, "GET", sdistPath+".metadata"); res.StatusCode != 404 {
		t.Errorf(".metadata of a file without one: %d", res.StatusCode)
	}
	if res, body := w.get(t, "GET", wheelPath, "Range", "bytes=4-"); res.StatusCode != 206 || body != wheel[4:] {
		t.Errorf("a range: %d %q", res.StatusCode, body)
	}
}

func TestAFileWithAnotherHashIsNeverServed(t *testing.T) {
	w := start(t)
	w.ok(t, project)
	w.up.set(func() {
		for path, body := range w.up.files {
			w.up.files[path] = strings.ToUpper(body)
		}
	})
	for _, path := range []string{wheelPath, wheelPath + ".metadata"} {
		res, body := w.get(t, "GET", path)
		if res.StatusCode != 502 || strings.Contains(strings.ToUpper(body), "WHEEL") {
			t.Errorf("%s: %d %q", path, res.StatusCode, body)
		}
		if h := res.Header; h.Get("Cache-Control") != "" || h.Get("ETag") != "" {
			t.Errorf("the failure can be kept as the file: %v", h)
		}
	}
	if n := storedFiles(t, w); len(n) != 0 {
		t.Errorf("stored: %v", n)
	}
}

func storedFiles(t *testing.T, w *world) (paths []string) {
	t.Helper()
	_ = filepath.WalkDir(filepath.Join(w.Data, "pypi"), func(path string, e fs.DirEntry, err error) error {
		if err == nil && !e.IsDir() {
			paths = append(paths, path)
		}
		return nil
	})
	return paths
}

// after moves the clock.
func (w *world) after(d time.Duration) { w.now.Add(int64(d / time.Second)) }

func TestThePageIsRevalidated(t *testing.T) {
	w := start(t)
	w.ok(t, project)
	w.after(9 * time.Minute)
	first := w.ok(t, project)
	if asked := w.up.requests(); len(asked) != 1 {
		t.Fatalf("a fresh page: %v", asked)
	}
	w.after(2 * time.Minute)
	for range 2 { // the 304 makes the page fresh again
		if w.ok(t, project) != first {
			t.Error("another page after a 304")
		}
	}
	if asked := w.up.requests(); len(asked) != 1 || !strings.HasSuffix(asked[0], " 304") {
		t.Fatalf("want one 304: %v", asked)
	}
	// A new release: its file can be fetched.
	w.up.set(func() {
		w.up.files[hexDir+"tiny_pkg-2.0.zip"] = "two"
		w.up.pages["tiny-pkg"] = page(`{"filename":"tiny_pkg-2.0.zip","url":"` + w.up.URL + `/packages/` + hexDir + `tiny_pkg-2.0.zip","hashes":{"sha256":"` + sum("two") + `"}}`)
	})
	w.after(11 * time.Minute)
	if body := w.ok(t, project); !strings.Contains(body, "tiny_pkg-2.0.zip") {
		t.Errorf("the new release is missing: %s", body)
	}
	if body := w.ok(t, root+"files/"+hexDir+"tiny_pkg-2.0.zip"); body != "two" {
		t.Errorf("%q", body)
	}
}

func TestAStalePageIsServedWhenTheUpstreamFails(t *testing.T) {
	w := start(t)
	good := w.ok(t, project)
	w.after(time.Hour)
	old := w.up.pages["tiny-pkg"]
	for name, change := range map[string]func(){
		"503":           func() { w.up.down = true },
		"no JSON":       func() { w.up.pages["tiny-pkg"] = "<html>" },
		"a cut page":    func() { w.up.pages["tiny-pkg"] = old[:len(old)-5] },
		"no files list": func() { w.up.pages["tiny-pkg"] = `{"message":"x"}` },
	} {
		w.up.set(change)
		if body := w.ok(t, project); body != good {
			t.Errorf("%s: %s", name, body)
		}
		w.up.set(func() { w.up.down, w.up.pages["tiny-pkg"] = false, old })
	}
	if n := strings.Count(w.log.String(), "origin=stale"); n != 4 {
		t.Errorf("%d stale answers in the log:\n%s", n, w.log)
	}
	// A project that PyPI took away is no failure.
	w.up.set(func() { delete(w.up.pages, "tiny-pkg") })
	if res, _ := w.get(t, "GET", project); res.StatusCode != 404 {
		t.Errorf("a removed project: %d", res.StatusCode)
	}
}

func TestHalfAPageDoesNotLookWhole(t *testing.T) {
	w := start(t)
	w.ok(t, project)
	w.exec(t, "update pypi_index set body = substring(body for length(body) - 20)")
	for _, accept := range []string{jsonType, "text/html"} {
		req, _ := http.NewRequest("GET", w.URL+project, nil)
		req.Header.Set("Authorization", "Bearer "+w.agent)
		req.Header.Set("Accept", accept)
		res, err := http.DefaultClient.Do(req)
		if err == nil {
			_, err = io.Copy(io.Discard, res.Body)
			res.Body.Close()
		}
		if err == nil {
			t.Errorf("%s: the answer ended well", accept)
		}
	}
}

func TestWithoutAStoredPageTheFailureIsAnAnswer(t *testing.T) {
	w := start(t, func(c *config.Config) { c.Limits.PyPIIndex = 2000 })
	if res, _ := w.get(t, "GET", root+"simple/no-such-project/"); res.StatusCode != 404 {
		t.Errorf("an unknown project: %d", res.StatusCode)
	}
	w.up.set(func() { w.up.pages["big"] = `{"padding":"` + strings.Repeat("x", 2000) + `","files":[]}` })
	if res, _ := w.get(t, "GET", root+"simple/big/"); res.StatusCode != 502 || !strings.Contains(w.log.String(), "too large") {
		t.Errorf("a page over the limit: %d\n%s", res.StatusCode, w.log)
	}
	w.up.set(func() { w.up.down = true })
	if res, _ := w.get(t, "GET", project); res.StatusCode != 502 {
		t.Errorf("the upstream down: %d", res.StatusCode)
	}
}

func TestOnePageIsFetchedOnce(t *testing.T) {
	w := start(t)
	hold := make(chan struct{})
	w.up.set(func() { w.up.hold = hold })
	const clients = 12
	var wg sync.WaitGroup
	for range clients {
		wg.Go(func() {
			if res, _ := w.get(t, "GET", project); res.StatusCode != 200 {
				t.Errorf("%d", res.StatusCode)
			}
		})
	}
	time.Sleep(300 * time.Millisecond) // all wait on the one fetch by now
	close(hold)
	wg.Wait()
	if asked := w.up.requests(); len(asked) != 1 {
		t.Errorf("the upstream was asked %d times", len(asked))
	}
	log := w.log.String()
	if strings.Count(log, "origin=fill") != 1 || strings.Count(log, "origin=join") == 0 {
		t.Errorf("the log:\n%s", log)
	}
}

// Whatever a page names, only files of the upstream's own host, with a hash
// and a plain name, are taken over.
func TestThePageIsNotTrusted(t *testing.T) {
	w := start(t)
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("another host was asked") }))
	defer other.Close()
	entry := func(name, url, sha string) string {
		b, _ := json.Marshal(map[string]any{"filename": name, "url": url, "hashes": map[string]string{"sha256": sha}})
		return string(b)
	}
	base := w.up.URL + "/packages/"
	good := entry("x-1.zip", base+hexDir+"x-1.zip", sum("x"))
	w.up.set(func() {
		w.up.files[hexDir+"x-1.zip"] = "x"
		w.up.pages["x"] = page(
			entry("a-1.zip", other.URL+"/packages/"+hexDir+"a-1.zip", sum("x")),
			entry("b-1.zip", base+"../"+hexDir+"b-1.zip", sum("x")),
			entry("../c-1.zip", base+hexDir+"../c-1.zip", sum("x")),
			entry("../d-1.zip", base+hexDir+"%2e%2e%2fd-1.zip", sum("x")),
			entry("e-1.zip", base+hexDir+"f-1.zip", sum("x")),
			entry("g-1.zip", base+hexDir+"g-1.zip", ""),
			entry("h-1.zip", base+hexDir+"h-1.zip", "../../x"),
			entry(`i"><script>.zip`, base+hexDir+url.PathEscape(`i"><script>.zip`), sum("x")),
			entry("x-1.zip.metadata", base+hexDir+"x-1.zip.metadata", sum("x")),
			entry("j-1.zip", strings.Replace(base, "http://", "http://user@", 1)+hexDir+"j-1.zip", sum("x")),
			good, good, // twice: one row
		)
	})
	body := w.ok(t, root+"simple/x/")
	if n := strings.Count(body, "<a "); n != 2 || strings.Contains(body, "script") {
		t.Errorf("%d links, want the two of x-1.zip:\n%s", n, body)
	}
	var rows int
	if err := w.Pool.QueryRow(context.Background(), "select count(*) from pypi_file").Scan(&rows); err != nil || rows != 1 {
		t.Errorf("%d rows: %v", rows, err)
	}
	if !strings.Contains(w.log.String(), "files=10") {
		t.Errorf("the log does not tell what was left out:\n%s", w.log)
	}

	// A page cannot take over the file of another project.
	w.up.set(func() { w.up.pages["y"] = page(entry("x-1.zip", base+hexDir+"x-1.zip", sum("evil"))) })
	w.ok(t, root+"simple/y/")
	if body := w.ok(t, root+"files/"+hexDir+"x-1.zip"); body != "x" {
		t.Errorf("%q", body)
	}
}

func TestThisIsNoOpenProxy(t *testing.T) {
	w := start(t)
	w.ok(t, project)
	w.up.set(func() { w.up.files[hexDir+"unknown-1.zip"] = "on the upstream, in no page" })
	w.up.requests()
	for _, path := range []string{
		"files/" + hexDir + "unknown-1.zip",
		"files/" + hexDir + "unknown-1.zip.metadata",
		"files/" + hexDir,
		"files/source/t/tiny/tiny_pkg-1.0.zip",
		"files/https:/example.org/x/y",
		"simple/",
		"simple",
		"",
		"json/tiny-pkg",
	} {
		if res, _ := w.get(t, "GET", root+path); res.StatusCode != 404 {
			t.Errorf("%s: %d", path, res.StatusCode)
		}
	}
	for _, path := range []string{"/artifacts/pypi", "/artifacts/pypi/", "/artifacts/pypi/nope/simple/tiny-pkg/", "/artifacts/pypi/npmjs/simple/tiny-pkg/"} {
		if res, _ := w.get(t, "GET", path); res.StatusCode != 404 {
			t.Errorf("%s: %d", path, res.StatusCode)
		}
	}
	if asked := w.up.requests(); len(asked) != 0 {
		t.Errorf("the upstream was asked %v", asked)
	}
	for _, method := range []string{"PUT", "POST", "DELETE"} {
		if res, _ := w.get(t, method, project); res.StatusCode != 405 {
			t.Errorf("%s: %d", method, res.StatusCode)
		}
	}
}

func TestACredentialIsRequired(t *testing.T) {
	w := start(t)
	w.ok(t, project)
	w.ok(t, wheelPath)
	for _, path := range []string{project, wheelPath, wheelPath + ".metadata"} {
		if res, _ := w.Request(t, "GET", path, "", ""); res.StatusCode != 401 {
			t.Errorf("%s: %d", path, res.StatusCode)
		}
	}
	// What pip sends from a netrc: a platform JWT goes with the user oauth2.
	req, _ := http.NewRequest("GET", w.URL+project, nil)
	req.SetBasicAuth("oauth2", w.agent)
	if res, _ := w.Do(t, req); res.StatusCode != 200 {
		t.Errorf("Basic with a token: %d", res.StatusCode)
	}
}

func TestTheLogTellsWhereAnAnswerCameFrom(t *testing.T) {
	w := start(t)
	w.ok(t, project)
	w.ok(t, project)
	w.store(t, wheelPath)
	w.ok(t, wheelPath)
	var got []string
	for line := range strings.Lines(w.log.String()) {
		if _, answer, ok := strings.Cut(line, `msg="pypi: answered" `); ok {
			got = append(got, strings.TrimSpace(answer))
		}
	}
	file := "repository=pypi path=files/" + hexDir + "tiny_pkg-1.0-py3-none-any.whl origin="
	want := []string{"repository=pypi path=simple/tiny-pkg/ origin=fill", "repository=pypi path=simple/tiny-pkg/ origin=hit", file + "fill", file + "hit"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("got  %q\nwant %q", got, want)
	}
	if strings.Contains(w.log.String(), w.agent) {
		t.Error("the token is in the log")
	}
}

func (w *world) sweep(t *testing.T, body string) string {
	t.Helper()
	res, answer := w.Request(t, "POST", "/artifacts/api/mirror/gc/sweep", w.Idp.System(t), body)
	if res.StatusCode != 200 {
		t.Fatalf("sweep: %d %s", res.StatusCode, answer)
	}
	for _, line := range strings.SplitAfter(answer, "},") {
		if strings.Contains(line, `"pypi-proxy"`) {
			return line
		}
	}
	t.Fatalf("no pypi line: %s", answer)
	return ""
}

func (w *world) indexes(t *testing.T) (n int) {
	t.Helper()
	if err := w.Pool.QueryRow(context.Background(), "select count(*) from pypi_index").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (w *world) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := w.Pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

func TestEvictionByLastAccess(t *testing.T) {
	w := start(t)
	w.ok(t, project)
	for _, path := range []string{wheelPath, wheelPath + ".metadata", sdistPath} {
		w.store(t, path)
	}
	const day = 24 * time.Hour
	w.exec(t, "update stored_file set stored_at = to_timestamp($1), accessed_at = null", w.now.Load())

	res, body := w.Request(t, "GET", "/artifacts/api/mirror/repositories/pypi/packages", w.Idp.Admin(t), "")
	if res.StatusCode != 200 || !strings.Contains(body, `"evictionWindow":"P90D"`) || !strings.Contains(body, `"name":"tiny-pkg"`) ||
		!strings.Contains(body, `"version":"0.9","labels":[],"files":["tiny_pkg-0.9.tar.gz"]`) ||
		!strings.Contains(body, `"files":["tiny_pkg-1.0-py3-none-any.whl","tiny_pkg-1.0-py3-none-any.whl.metadata"]`) {
		t.Errorf("packages: %d %s", res.StatusCode, body)
	}

	w.after(89 * day)
	if line := w.sweep(t, ""); !strings.Contains(line, `"deleted":0,"kept":3`) {
		t.Errorf("inside the window: %s", line)
	}
	// One file is read on the last day, with a HEAD.
	w.get(t, "HEAD", wheelPath)
	w.exec(t, "update stored_file set accessed_at = to_timestamp($1) where accessed_at is not null", w.now.Load())
	w.after(2 * day)
	if line := w.sweep(t, `{"dryRun":true}`); !strings.Contains(line, `"condemned":2`) || len(storedFiles(t, w)) != 3 {
		t.Errorf("dry run: %s", line)
	}
	if line := w.sweep(t, ""); !strings.Contains(line, `"deleted":2,"kept":1`) {
		t.Errorf("past the window: %s", line)
	}
	if left := storedFiles(t, w); len(left) != 1 || !strings.HasSuffix(left[0], ".whl") {
		t.Errorf("left: %v", left)
	}
	if n := w.indexes(t); n != 1 {
		t.Errorf("the index of a stored file went: %d", n)
	}
	// An evicted file comes back.
	w.store(t, sdistPath)
	w.exec(t, "update stored_file set stored_at = to_timestamp($1), accessed_at = null", w.now.Load())
	w.after(91 * day)
	// An index that was read lately stays, also without a stored file.
	w.up.set(func() { w.up.pages["other"] = page() })
	w.ok(t, root+"simple/other/")
	w.sweep(t, "")
	if left := storedFiles(t, w); len(left) != 0 || w.indexes(t) != 1 {
		t.Errorf("left: %v, %d indexes", left, w.indexes(t))
	}
	if res, _ := w.get(t, "GET", wheelPath); res.StatusCode != 404 {
		t.Errorf("a file whose index is gone: %d", res.StatusCode)
	}
}

func TestTheGraceHoldsAYoungFile(t *testing.T) {
	w := start(t, func(c *config.Config) { c.Mirror.EvictionWindows["pypi-proxy"] = time.Hour })
	w.ok(t, project)
	w.store(t, wheelPath)
	w.exec(t, "update stored_file set stored_at = to_timestamp($1), accessed_at = null", w.now.Load())
	w.after(6 * 24 * time.Hour)
	if line := w.sweep(t, ""); !strings.Contains(line, `"withheld":1`) {
		t.Errorf("%s", line)
	}
}

// orphanPins is a complete set of pins: without one the sweep of the hosted
// repositories refuses.
const orphanPins = `{"pins":{` +
	`"deployments":{"pins":[{"applicationName":"qits-artifacts","shas":["aaaa","bbbb"]}]},` +
	`"dependencies":{"generatedAt":"2026-09-04T20:00:00Z","repositories":[{"name":"qits-githost-service","status":"OK"}],` +
	`"pins":[{"ecosystem":"maven","name":"eu.wohlben.qits:qits-blobstore","version":"2026.903.85122","repository":"qits-githost-service","manifestPath":"pom.xml"}]},` +
	`"workspaceLaunches":{"generatedAt":"2026-09-05T06:00:00Z","pins":[{"image":"qits/workspace","version":"2026.903.120000","launches":"workspace"}]},` +
	`"projectLaunches":{"generatedAt":"2026-09-05T06:00:00Z","pins":[{"image":"qits/project-agent","version":"2026.903.090000","launches":"agent"}]},` +
	`"runnerImages":{"generatedAt":"2026-12-22T22:00:00Z","pins":[{"image":"qits/qits-system-runner-go","version":"2026.1222.191349","targets":[{"name":"qits-laptop","reason":"PINNED"}]}]}}}`

func TestTheOrphanSweepCoversTheCache(t *testing.T) {
	w := start(t)
	w.ok(t, project)
	w.store(t, wheelPath)
	dir := filepath.Join(w.Data, "pypi", "pypi", "files", filepath.FromSlash(hexDir))
	orphan := filepath.Join(dir, "orphan-1.zip")
	if err := os.WriteFile(orphan, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-60 * 24 * time.Hour)
	if err := os.Chtimes(orphan, old, old); err != nil {
		t.Fatal(err)
	}
	res, body := w.Request(t, "POST", "/artifacts/api/gc/sweep", w.Idp.System(t), orphanPins)
	if res.StatusCode != 200 {
		t.Fatalf("%d %s", res.StatusCode, body)
	}
	if left := storedFiles(t, w); len(left) != 1 || left[0] != strings.TrimSuffix(orphan, "orphan-1.zip")+"tiny_pkg-1.0-py3-none-any.whl" {
		t.Errorf("left: %v\n%s", left, body)
	}
}

func TestVersionOf(t *testing.T) {
	for file, want := range map[string]string{
		"tiny_pkg-1.0-py3-none-any.whl":      "1.0",
		"Tiny.Pkg-1.0-1-cp312-cp312-x86.whl": "1.0",
		"tiny-pkg-1.0-beta1.tar.gz":          "1.0-beta1",
		"tiny_pkg-1.0-py2.7.egg":             "1.0",
		"tiny-pkg-1.0.zip":                   "1.0",
		"other.zip":                          "other.zip",
	} {
		if got := pypi.VersionOf("tiny-pkg", file); got != want {
			t.Errorf("%s: %q, want %q", file, got, want)
		}
	}
}
