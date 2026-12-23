package huggingface_test

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/config"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/families"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

func sha(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func gitBlob(s string) string {
	h := sha1.Sum([]byte(fmt.Sprintf("blob %d\x00%s", len(s), s)))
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

const (
	model   = "acme/tiny"
	commit1 = "1111111111111111111111111111111111111111"
	commit2 = "2222222222222222222222222222222222222222"
	small   = `{"a": 1}`
)

// big has more than one chunk before the last 64 KiB, which internal/fill
// keeps until the digest matched.
var big = strings.Repeat("0123456789abcdef", 3<<20/16)

// fakeHub is huggingface.co, and on a second host its CDN. As the real one it
// answers for a file with a redirect: a big one to a signed URL on the CDN, a
// small one to itself.
type fakeHub struct {
	*httptest.Server
	cdn *httptest.Server

	mu   sync.Mutex
	refs map[string]string // branch -> commit
	// bodies of the files, by path. promised is what the headers and trees
	// tell about, when it is not the body.
	bodies   map[string]string
	promised map[string]string
	down     bool
	asked    []string // method, path and query
	// hold, when set, keeps every API answer until it is closed.
	hold chan struct{}
	// cut, when positive, ends the next CDN answer after that many bytes, and
	// the signature of its URL with it.
	cut       int
	signature int
	// elsewhere, when set, is where big files are redirected to.
	elsewhere string
}

func (f *fakeHub) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

// requests returns what was asked since the last call.
func (f *fakeHub) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	asked := f.asked
	f.asked = nil
	return asked
}

func (f *fakeHub) told(path string) string {
	if p, ok := f.promised[path]; ok {
		return p
	}
	return f.bodies[path]
}

func no(w http.ResponseWriter, code string) {
	w.Header().Set("X-Error-Code", code)
	w.Header().Set("X-Error-Message", "no: "+code)
	w.WriteHeader(http.StatusNotFound)
}

func (f *fakeHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	hold := f.hold
	f.asked = append(f.asked, r.Method+" "+r.URL.RequestURI())
	f.mu.Unlock()
	if hold != nil {
		<-hold
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" || r.Header.Get("X-Secret") != "" {
		w.WriteHeader(http.StatusTeapot) // the caller's credential must stay here
		return
	}
	if f.down {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	commitOf := func(rev string) string {
		if c, ok := f.refs[rev]; ok {
			return c
		}
		if rev == commit1 || rev == commit2 {
			return rev
		}
		return ""
	}
	if rest, ok := strings.CutPrefix(r.URL.Path, "/moved/on/resolve/"); ok {
		w.Header().Set("Location", "/"+model+"/resolve/"+rest)
		w.WriteHeader(http.StatusTemporaryRedirect)
		return
	}
	if rest, ok := strings.CutPrefix(r.URL.Path, "/api/models/"+model+"/"); ok {
		kind, rest, _ := strings.Cut(rest, "/")
		if kind == "revision" {
			c := commitOf(rest)
			if c == "" {
				no(w, "RevisionNotFound")
				return
			}
			fmt.Fprintf(w, `{"id":"acme/tiny","sha":%q,"nested":{"sha":"x","xetHash":"x"},"siblings":[{"rfilename":"config.json"}]}`, c)
			return
		}
		rev, _, _ := strings.Cut(rest, "/")
		if commitOf(rev) == "" {
			no(w, "RevisionNotFound")
			return
		}
		f.tree(w, r)
		return
	}
	if rest, ok := strings.CutPrefix(r.URL.Path, "/"+model+"/resolve/"); ok {
		rev, path, _ := strings.Cut(rest, "/")
		c := commitOf(rev)
		if c == "" {
			no(w, "RevisionNotFound")
			return
		}
		if _, ok := f.bodies[path]; !ok {
			no(w, "EntryNotFound")
			return
		}
		told := f.told(path)
		w.Header().Set("X-Repo-Commit", c)
		w.Header().Set("X-Linked-Size", strconv.Itoa(len(told)))
		w.Header().Set("X-Xet-Hash", "x")
		if len(told) < 1000 {
			w.Header().Set("X-Linked-Etag", `"`+gitBlob(told)+`"`)
			w.Header().Set("Location", "/api/resolve-cache/"+path+"?etag=x")
			w.WriteHeader(http.StatusTemporaryRedirect)
			return
		}
		w.Header().Set("X-Linked-Etag", `"`+sha(told)+`"`)
		to := f.cdn.URL
		if f.elsewhere != "" {
			to = f.elsewhere
		}
		w.Header().Set("Location", fmt.Sprintf("%s/%s?Signature=SECRET%d", to, strings.ReplaceAll(url.PathEscape(path), "%2F", "/"), f.signature))
		w.WriteHeader(http.StatusFound)
		return
	}
	if path, ok := strings.CutPrefix(r.URL.Path, "/api/resolve-cache/"); ok {
		_, _ = io.WriteString(w, f.bodies[path])
		return
	}
	// What the hub says of a model it does not know.
	w.Header().Set("X-Error-Message", "Invalid username or password.")
	w.WriteHeader(http.StatusUnauthorized)
}

// tree lists one file a page, from the cursor on.
func (f *fakeHub) tree(w http.ResponseWriter, r *http.Request) {
	var paths []string
	for path := range f.bodies {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	at, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Query().Get("cursor"), "a=/"))
	size := len(paths)
	if r.URL.Query().Get("limit") != "" {
		size = 1
	}
	var entries []string
	for _, path := range paths[at:min(at+size, len(paths))] {
		body := f.told(path)
		entry := fmt.Sprintf(`{"type":"file","oid":%q,"size":%d,"path":%q}`, gitBlob(body), len(body), path)
		if len(body) >= 1000 {
			entry = fmt.Sprintf(`{"type":"file","oid":"x","size":%d,"lfs":{"oid":%q,"size":%[1]d,"pointerSize":132},"xetHash":"abc","path":%[3]q}`, len(body), sha(body), path)
		}
		entries = append(entries, entry)
	}
	if next := at + size; next < len(paths) {
		q := r.URL.Query()
		q.Set("cursor", fmt.Sprintf("a=/%d", next))
		w.Header().Set("Link", "<"+f.URL+r.URL.Path+"?"+q.Encode()+`>; rel="next"`)
	}
	_, _ = io.WriteString(w, "["+strings.Join(entries, ",")+"]")
}

func (f *fakeHub) serveCDN(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.asked = append(f.asked, "CDN "+r.URL.Path+" "+r.Header.Get("Range"))
	body, cut := f.bodies[strings.TrimPrefix(r.URL.Path, "/")], f.cut
	valid := r.URL.Query().Get("Signature") == fmt.Sprintf("SECRET%d", f.signature)
	if cut > 0 {
		f.cut = 0
		f.signature++
	}
	f.mu.Unlock()
	switch {
	case r.Header.Get("Authorization") != "":
		w.WriteHeader(http.StatusTeapot)
	case !valid:
		w.WriteHeader(http.StatusForbidden)
	case cut > 0:
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		_, _ = io.WriteString(w, body[:cut])
	default:
		http.ServeContent(w, r, "", time.Time{}, strings.NewReader(body))
	}
}

type world struct {
	*testkit.Env
	up    *fakeHub
	agent string
	now   *atomic.Int64
	log   *lockedBuffer
}

// start serves a cache in front of a fake hub with one model, acme/tiny.
func start(t *testing.T, change ...func(*config.Config)) *world {
	t.Helper()
	up := &fakeHub{
		refs:     map[string]string{"main": commit1, "refs/pr/1": commit2},
		bodies:   map[string]string{"config.json": small, "onnx/model v1#.onnx": big},
		promised: map[string]string{},
	}
	up.Server = httptest.NewServer(up)
	t.Cleanup(up.Close)
	up.cdn = httptest.NewServer(http.HandlerFunc(up.serveCDN))
	t.Cleanup(up.cdn.Close)
	w := &world{up: up, now: &atomic.Int64{}, log: &lockedBuffer{}}
	w.now.Store(time.Now().Unix())
	w.Env = testkit.Start(t, testkit.Options{
		Families: families.All(),
		Now:      func() time.Time { return time.Unix(w.now.Load(), 0) },
		Config: func(c *config.Config) {
			c.Mirror.HuggingFaceUpstream = up.URL
			c.Mirror.HuggingFaceRedirectHosts = []string{strings.TrimPrefix(up.cdn.URL, "http://")}
			c.Mirror.EvictionHuggingFacePins = nil
			for _, f := range change {
				f(c)
			}
		},
	})
	w.Deps.Log = slog.New(slog.NewTextHandler(w.log, nil))
	w.agent = w.Idp.Agent(t)
	return w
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

// store reads the file at path and waits until its body is stored: the client
// gets the last byte before that.
func (w *world) store(t *testing.T, path, body string) {
	t.Helper()
	if got := w.ok(t, path); got != body {
		t.Fatalf("%s: %d bytes, want %d", path, len(got), len(body))
	}
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if _, err := w.Deps.Files.Get(context.Background(), blob(body)); err == nil {
			return
		} else if time.Now().After(end) {
			t.Fatalf("%s: %v", path, err)
		}
	}
}

// blob is where body is on the volume.
func blob(body string) string {
	digest := gitBlob(body)
	if len(body) >= 1000 {
		digest = sha(body)
	}
	return "huggingface/hf/blobs/" + digest[:2] + "/" + digest
}

const (
	root    = "/artifacts/huggingface/hf/"
	api     = root + "api/models/" + model
	bigName = "onnx/model%20v1%23.onnx"
	files1  = root + model + "/resolve/" + commit1 + "/"
	query   = "?recursive=true&expand=false"
)

// after moves the clock.
func (w *world) after(d time.Duration) { w.now.Add(int64(d / time.Second)) }

func (w *world) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := w.Pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

func (w *world) count(t *testing.T, table string) (n int) {
	t.Helper()
	if err := w.Pool.QueryRow(context.Background(), "select count(*) from "+table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (w *world) stored(t *testing.T) (paths []string) {
	t.Helper()
	_ = filepath.WalkDir(filepath.Join(w.Data, "huggingface"), func(path string, e fs.DirEntry, err error) error {
		if err == nil && !e.IsDir() {
			rel, _ := filepath.Rel(w.Data, path)
			paths = append(paths, filepath.ToSlash(rel))
		}
		return nil
	})
	return paths
}

func TestTheTreeOfACommit(t *testing.T) {
	w := start(t)
	res, body := w.get(t, "GET", api+"/tree/"+commit1+query)
	want := fmt.Sprintf(`[{"type":"file","oid":"%s","size":8,"path":"config.json"},`+
		`{"type":"file","oid":"x","size":%d,"lfs":{"oid":"%s","size":%[2]d,"pointerSize":132},"path":"onnx/model v1#.onnx"}]`, gitBlob(small), len(big), sha(big))
	if res.StatusCode != 200 || body != want || res.Header.Get("Content-Type") != "application/json" || res.Header.Get("Link") != "" {
		t.Errorf("%d %v\ngot  %s\nwant %s", res.StatusCode, res.Header, body, want)
	}
	if res, body := w.get(t, "HEAD", api+"/tree/"+commit1+query); res.StatusCode != 200 || body != "" {
		t.Errorf("HEAD: %d %q", res.StatusCode, body)
	}
	// It is there for good, in every spelling of the query.
	w.up.set(func() { w.up.down = true })
	w.after(80 * 24 * time.Hour)
	for _, q := range []string{query, "?recursive=True&expand=False", "?recursive=1&unknown=x"} {
		if got := w.ok(t, api+"/tree/"+commit1+q); got != want {
			t.Errorf("%s: %s", q, got)
		}
	}
	if asked := w.up.requests(); len(asked) != 1 || asked[0] != "GET /api/models/acme/tiny/tree/"+commit1+"?recursive=true" {
		t.Errorf("the upstream was asked %v", asked)
	}
	for _, q := range []string{"?recursive=maybe", "?limit=0", "?limit=x", "?cursor=" + strings.Repeat("x", 2048)} {
		if res, _ := w.get(t, "GET", api+"/tree/"+commit1+q); res.StatusCode != 400 {
			t.Errorf("%.20s: %d", q, res.StatusCode)
		}
	}
}

func TestTheInfoOfARevision(t *testing.T) {
	w := start(t)
	want := `{"id":"acme/tiny","sha":"%s","nested":{"sha":"x"},"siblings":[{"rfilename":"config.json"}]}`
	for path, commit := range map[string]string{
		"":                        commit1,
		"/revision/main":          commit1,
		"/revision/refs%2Fpr%2F1": commit2,
		"/revision/" + commit2:    commit2,
	} {
		if got := w.ok(t, api+path); got != fmt.Sprintf(want, commit) {
			t.Errorf("%s: %s", path, got)
		}
	}
}

func TestABranchIsRenewedAndMayBeStale(t *testing.T) {
	w := start(t)
	tree, file := api+"/tree/main"+query, root+model+"/resolve/main/config.json"
	at := func(want, origin string) {
		t.Helper()
		for _, path := range []string{tree, file} {
			res, body := w.get(t, "GET", path)
			if res.StatusCode != 200 || res.Header.Get("X-Repo-Commit") != want || res.Header.Get("Cache-Control") != "no-cache" {
				t.Errorf("%s: %d %v %s, want %s", path, res.StatusCode, res.Header, body, want)
			}
		}
		if !strings.Contains(w.log.String(), "path=api/models/acme/tiny/tree/main commit="+want+" origin="+origin+"\n") {
			t.Errorf("no answer from %s at %s in the log:\n%s", origin, want, w.log)
		}
	}
	at(commit1, "fill")
	w.up.set(func() { w.up.refs["main"] = commit2 })
	w.up.requests()
	w.after(9 * time.Minute)
	at(commit1, "hit")
	if asked := w.up.requests(); len(asked) != 0 {
		t.Errorf("a fresh branch: %v", asked)
	}
	w.after(2 * time.Minute)
	w.up.set(func() { w.up.down = true })
	at(commit1, "stale")
	w.up.set(func() { w.up.down = false })
	at(commit2, "fill")
	// A branch the upstream took away is no failure. Its commit stays.
	w.after(time.Hour)
	w.up.set(func() { delete(w.up.refs, "main") })
	if res, _ := w.get(t, "GET", tree); res.StatusCode != 404 || res.Header.Get("X-Error-Code") != "RevisionNotFound" {
		t.Errorf("a removed branch: %d %v", res.StatusCode, res.Header)
	}
	w.ok(t, api+"/tree/"+commit2+query)
}

func TestAFileHeadFirst(t *testing.T) {
	w := start(t)
	for name, want := range map[string]string{"config.json": small, bigName: big} {
		etag := `"` + gitBlob(want) + `"`
		if want == big {
			etag = `"` + sha(want) + `"`
		}
		check := func(res *http.Response, status int) {
			t.Helper()
			h := res.Header
			if res.StatusCode != status || h.Get("ETag") != etag || h.Get("X-Linked-Etag") != etag || h.Get("X-Repo-Commit") != commit1 ||
				h.Get("X-Linked-Size") != strconv.Itoa(len(want)) || h.Get("Accept-Ranges") != "bytes" ||
				h.Get("Content-Type") != "application/octet-stream" || h.Get("X-Xet-Hash") != "" || h.Get("Location") != "" ||
				!strings.Contains(h.Get("Cache-Control"), "immutable") {
				t.Errorf("%s: %d %v", name, res.StatusCode, h)
			}
		}
		res, _ := w.get(t, "HEAD", files1+name)
		check(res, 200)
		if res.ContentLength != int64(len(want)) {
			t.Errorf("HEAD: length %d", res.ContentLength)
		}
		if asked := w.up.requests(); len(asked) != 1 || !strings.HasPrefix(asked[0], "HEAD ") {
			t.Errorf("a HEAD asked for %v", asked)
		}
		w.store(t, files1+name, want)
		w.up.set(func() { w.up.down = true })
		w.up.requests()
		res, body := w.get(t, "GET", files1+name, "Accept-Encoding", "gzip")
		check(res, 200)
		if body != want || res.Header.Get("Content-Encoding") != "" {
			t.Errorf("%s: %d bytes %v", name, len(body), res.Header)
		}
		res, body = w.get(t, "GET", files1+name, "Range", "bytes=4-6")
		check(res, 206)
		if body != want[4:7] || res.Header.Get("Content-Range") != fmt.Sprintf("bytes 4-6/%d", len(want)) {
			t.Errorf("a range: %q %v", body, res.Header)
		}
		if res, _ := w.get(t, "GET", files1+name, "Range", "bytes=99999999-"); res.StatusCode != 416 {
			t.Errorf("a range behind the end: %d", res.StatusCode)
		}
		if res, _ := w.get(t, "GET", files1+name, "If-None-Match", etag); res.StatusCode != 304 {
			t.Errorf("If-None-Match: %d", res.StatusCode)
		}
		if asked := w.up.requests(); len(asked) != 0 {
			t.Errorf("a stored file asked for %v", asked)
		}
		w.up.set(func() { w.up.down = false })
	}
	// The other commit has the same bytes: no second fetch of them.
	w.ok(t, root+model+"/resolve/"+commit2+"/config.json")
	if asked := w.up.requests(); len(asked) != 1 || !strings.HasPrefix(asked[0], "HEAD ") || len(w.stored(t)) != 2 {
		t.Errorf("asked %v, stored %v", asked, w.stored(t))
	}
}

func TestAWarmModelNeedsNoUpstream(t *testing.T) {
	w := start(t)
	pass := func() {
		t.Helper()
		w.ok(t, api+"/tree/"+commit1+query)
		for name, body := range map[string]string{"config.json": small, bigName: big} {
			if res, _ := w.get(t, "HEAD", files1+name); res.StatusCode != 200 {
				t.Errorf("HEAD %s: %d", name, res.StatusCode)
			}
			w.store(t, files1+name, body)
		}
	}
	pass()
	w.up.Close()
	w.up.cdn.Close()
	from := len(w.log.String())
	w.after(30 * 24 * time.Hour)
	pass()
	if log := w.log.String()[from:]; strings.Count(log, "origin=hit") != 5 || strings.Count(log, "answered") != 5 {
		t.Errorf("the log:\n%s", log)
	}
}

func TestAFileWithAnotherDigestIsNeverComplete(t *testing.T) {
	w := start(t)
	w.up.set(func() {
		w.up.promised["config.json"] = strings.ToUpper(small)
		w.up.promised["onnx/model v1#.onnx"] = strings.ToUpper(big)
	})
	res, body := w.get(t, "GET", files1+"config.json")
	if res.StatusCode != 502 || strings.Contains(body, `"a"`) {
		t.Errorf("a small file: %d %q", res.StatusCode, body)
	}
	for _, name := range []string{"ETag", "Cache-Control", "X-Repo-Commit", "X-Linked-Etag", "X-Linked-Size"} {
		if res.Header.Get(name) != "" {
			t.Errorf("the failure can be taken for the file: %s", name)
		}
	}
	req, _ := http.NewRequest("GET", w.URL+files1+bigName, nil)
	req.Header.Set("Authorization", "Bearer "+w.agent)
	// The digest may be known before the first byte is sent: then it is a
	// failure, or a connection that ends without an answer.
	if big, err := http.DefaultClient.Do(req); err == nil {
		defer big.Body.Close()
		if n, err := io.Copy(io.Discard, big.Body); err == nil && big.StatusCode != 502 {
			t.Errorf("a big file ended well after %d bytes: %d", n, big.StatusCode)
		}
	}
	if got := w.stored(t); len(got) != 0 {
		t.Errorf("stored: %v", got)
	}
}

func TestWhatIsNotThere(t *testing.T) {
	w := start(t)
	for path, code := range map[string]string{
		files1 + "nope.txt":                        "EntryNotFound",
		root + model + "/resolve/nope/x":           "RevisionNotFound",
		api + "/revision/nope":                     "RevisionNotFound",
		api + "/tree/" + strings.Repeat("3", 40):   "RevisionNotFound",
		root + "api/models/no/such":                "RepoNotFound",
		root + "no/such/resolve/" + commit1 + "/x": "RepoNotFound",
	} {
		for _, method := range []string{"HEAD", "GET"} {
			res, _ := w.get(t, method, path)
			if res.StatusCode != 404 || res.Header.Get("X-Error-Code") != code || res.Header.Get("X-Error-Message") == "" {
				t.Errorf("%s %s: %d %v", method, path, res.StatusCode, res.Header)
			}
			if commit := res.Header.Get("X-Repo-Commit"); (commit == commit1) != (code == "EntryNotFound") {
				t.Errorf("%s: commit %q", path, commit)
			}
		}
	}
	// Nothing of that is remembered.
	w.up.set(func() { w.up.bodies["nope.txt"] = "now" })
	if body := w.ok(t, files1+"nope.txt"); body != "now" {
		t.Errorf("%q", body)
	}
	w.up.set(func() { w.up.down = true })
	for _, path := range []string{api + "/revision/refs%2Fpr%2F1", api + "/tree/" + commit2, files1 + "config.json"} {
		if res, _ := w.get(t, "GET", path); res.StatusCode != 502 {
			t.Errorf("%s with the upstream down: %d", path, res.StatusCode)
		}
	}
}

func TestPages(t *testing.T) {
	w := start(t)
	first := api + "/tree/main" + query + "&limit=1"
	for range 2 {
		res, one := w.get(t, "GET", first)
		next, ok := strings.CutPrefix(res.Header.Get("Link"), "<"+w.URL)
		next, ok2 := strings.CutSuffix(next, `>; rel="next"`)
		// The next page is of the commit, wherever the branch goes.
		if !ok || !ok2 || !strings.HasPrefix(next, api+"/tree/"+commit1+"?") {
			t.Fatalf("Link: %q", res.Header.Get("Link"))
		}
		res, two := w.get(t, "GET", next)
		if res.StatusCode != 200 || res.Header.Get("Link") != "" || !strings.Contains(one, "config.json") || !strings.Contains(two, "model v1") || strings.Contains(two, "config") {
			t.Errorf("%d %v\n%s\n%s", res.StatusCode, res.Header, one, two)
		}
		w.up.set(func() { w.up.down = true })
	}
	res, _ := w.get(t, "HEAD", first, "X-Forwarded-Proto", "https")
	if want := "<https" + strings.TrimPrefix(w.URL, "http") + api; !strings.HasPrefix(res.Header.Get("Link"), want) {
		t.Errorf("Link: %q, want %s", res.Header.Get("Link"), want)
	}
}

func TestADocumentIsFetchedOnce(t *testing.T) {
	w := start(t)
	hold := make(chan struct{})
	w.up.set(func() { w.up.hold = hold })
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			if res, _ := w.get(t, "GET", api+"/tree/"+commit1+query); res.StatusCode != 200 {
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

func TestADocumentIsBounded(t *testing.T) {
	w := start(t, func(c *config.Config) { c.Limits.HuggingFaceDocument = 5000; c.Limits.HuggingFaceFile = 1 << 20 })
	bad := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "long"):
			_, _ = io.WriteString(rw, `["`+strings.Repeat("x", 5000)+`"]`)
		case strings.HasSuffix(r.URL.Path, "deep"):
			_, _ = io.WriteString(rw, strings.Repeat("[", 2000)+strings.Repeat("]", 2000))
		case strings.HasSuffix(r.URL.Path, "half"):
			_, _ = io.WriteString(rw, `[{"path":"a"}`)
		case strings.HasSuffix(r.URL.Path, "html"):
			_, _ = io.WriteString(rw, `<html>`)
		case strings.Contains(r.URL.Path, "/resolve/"): // a file of another commit
			rw.Header().Set("X-Repo-Commit", commit2)
			rw.Header().Set("X-Linked-Etag", gitBlob("x"))
			rw.Header().Set("X-Linked-Size", "1")
		case strings.HasSuffix(r.URL.Path, commit1): // an info of another commit
			_, _ = io.WriteString(rw, `{"sha":"`+commit2+`"}`)
		}
	}))
	defer bad.Close()
	if res, _ := w.get(t, "GET", files1+bigName); res.StatusCode != 413 {
		t.Errorf("a file over the limit: %d", res.StatusCode)
	}
	w.Deps.Config.Mirror.HuggingFaceUpstream = bad.URL
	for _, path := range []string{"/tree/" + commit1 + "/long", "/tree/" + commit1 + "/deep", "/tree/" + commit1 + "/half", "/tree/" + commit1 + "/html", "/revision/" + commit1} {
		if res, body := w.get(t, "GET", api+path); res.StatusCode != 502 {
			t.Errorf("%s: %d %.100s", path, res.StatusCode, body)
		}
	}
	if res, _ := w.get(t, "HEAD", files1+"other"); res.StatusCode != 502 {
		t.Errorf("a file of another commit: %d", res.StatusCode)
	}
	if n := w.count(t, "hf_document"); n != 0 {
		t.Errorf("%d documents", n)
	}
}

// The CDN breaks off, and its signed URL has run out by then.
func TestAResumeAsksForANewSignedURL(t *testing.T) {
	w := start(t)
	w.up.set(func() { w.up.cut = 2 << 20 })
	w.store(t, files1+bigName, big)
	var cdn []string
	for _, r := range w.up.requests() {
		if strings.HasPrefix(r, "CDN") {
			cdn = append(cdn, r)
		}
	}
	if len(cdn) != 2 || !strings.HasSuffix(cdn[0], " ") || !strings.Contains(cdn[1], "bytes=") {
		t.Errorf("the CDN was asked %q", cdn)
	}
	if strings.Contains(w.log.String(), "SECRET") {
		t.Errorf("a signature is in the log:\n%s", w.log)
	}
}

func TestARedirectToAnotherHostIsRefused(t *testing.T) {
	w := start(t)
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("another host was asked") }))
	defer other.Close()
	w.up.set(func() { w.up.elsewhere = other.URL })
	res, body := w.get(t, "GET", files1+bigName)
	if res.StatusCode != 502 || !strings.Contains(w.log.String(), "is not allowed") {
		t.Errorf("%d %s\n%s", res.StatusCode, body, w.log)
	}
	// An allowed host that cannot be reached: the error does not tell the URL.
	w.up.set(func() { w.up.elsewhere = "" })
	w.up.cdn.Close()
	if res, _ := w.get(t, "GET", files1+bigName); res.StatusCode != 502 {
		t.Errorf("the CDN away: %d", res.StatusCode)
	}
	signed := httptest.NewServer(http.RedirectHandler(w.up.cdn.URL+"/x?Signature=SECRET", http.StatusFound))
	defer signed.Close()
	w.Deps.Config.Mirror.HuggingFaceUpstream = signed.URL
	if res, _ := w.get(t, "GET", api+"/tree/"+commit1); res.StatusCode != 502 {
		t.Errorf("a document from the CDN: %d", res.StatusCode)
	}
	if strings.Contains(w.log.String(), "SECRET") {
		t.Errorf("a signature is in the log:\n%s", w.log)
	}
}

func TestARenamedModel(t *testing.T) {
	w := start(t)
	if body := w.ok(t, root+"moved/on/resolve/"+commit1+"/config.json"); body != small {
		t.Errorf("%q", body)
	}
}

func TestThisIsNoOpenProxy(t *testing.T) {
	w := start(t)
	for _, path := range []string{
		"", "acme/tiny", "acme/tiny/resolve/main", "acme/tiny/raw/main/config.json", "acme/tiny/resolve/main/config.json/",
		"datasets/acme/tiny/resolve/main/config.json", "api/datasets/acme/tiny", "api/whoami-v2", "api/models", "api/models/acme",
		"api/models/acme/tiny/xet-read-token/" + commit1, "api/models/acme/tiny/tree",
		"acme/ti%20ny/resolve/main/x", "acme/ti..ny/resolve/main/x", "acme%2Ftiny/x/resolve/main/x", "https:/example.org/resolve/main/x",
		"acme/tiny/resolve/ma%3Fin/x", "acme/tiny/resolve/a%252F..%252Fb/x", "acme/tiny/resolve/-x/x",
		"acme/tiny/resolve/main/a%0Ab", "acme/tiny/resolve/main/" + strings.Repeat("x", 1025),
	} {
		if res, _ := w.get(t, "GET", root+path); res.StatusCode != 404 {
			t.Errorf("%s: %d", path, res.StatusCode)
		}
	}
	// These are refused before.
	for _, path := range []string{"acme/tiny/resolve/main/%2e%2e/x", "acme/tiny/resolve/main/a%2F..%2Fx", "acme/tiny/resolve/main/a%5Cb", "acme/tiny/resolve/..%2Fmain/x", "acme/tiny/resolve/main/a%00b", "acme/tiny/resolve/main/%FF"} {
		if res, _ := w.get(t, "GET", root+path); res.StatusCode != 400 {
			t.Errorf("%s: %d", path, res.StatusCode)
		}
	}
	for _, path := range []string{"/artifacts/huggingface", "/artifacts/huggingface/", "/artifacts/huggingface/nope/acme/tiny/resolve/main/config.json", "/artifacts/huggingface/pypi/acme/tiny/resolve/main/config.json"} {
		if res, _ := w.get(t, "GET", path); res.StatusCode != 404 {
			t.Errorf("%s: %d", path, res.StatusCode)
		}
	}
	if asked := w.up.requests(); len(asked) != 0 {
		t.Errorf("the upstream was asked %v", asked)
	}
	for _, method := range []string{"PUT", "POST", "DELETE"} {
		if res, _ := w.get(t, method, api); res.StatusCode != 405 {
			t.Errorf("%s: %d", method, res.StatusCode)
		}
	}
}

func TestCredentials(t *testing.T) {
	w := start(t)
	// None goes to the upstream: the fake one answers 418 then.
	secret := []string{"Cookie", "a=b", "X-Secret", "x"}
	w.ok(t, api+"/tree/main"+query, secret...)
	for _, name := range []string{"config.json", bigName} {
		w.ok(t, files1+name, secret...)
	}
	// Without one there is no answer, also for what is stored.
	for _, path := range []string{api, api + "/tree/main" + query, files1 + "config.json"} {
		for _, method := range []string{"GET", "HEAD"} {
			if res, _ := w.Request(t, method, path, "", ""); res.StatusCode != 401 {
				t.Errorf("%s %s: %d", method, path, res.StatusCode)
			}
		}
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
		if strings.Contains(line, `"huggingface-proxy"`) {
			return line
		}
	}
	t.Fatalf("no huggingface line: %s", answer)
	return ""
}

const day = 24 * time.Hour

// fresh makes the stored files as old as the clock says.
func (w *world) fresh(t *testing.T) {
	t.Helper()
	w.exec(t, "update stored_file set stored_at = to_timestamp($1), accessed_at = null", w.now.Load())
}

func TestEvictionByLastAccess(t *testing.T) {
	w := start(t)
	w.ok(t, api+"/tree/main"+query)
	w.store(t, files1+"config.json", small)
	w.store(t, files1+bigName, big)
	w.fresh(t)

	res, body := w.Request(t, "GET", "/artifacts/api/mirror/repositories/hf/packages", w.Idp.Admin(t), "")
	if res.StatusCode != 200 || !strings.Contains(body, `"evictionWindow":"P90D"`) || !strings.Contains(body, `"name":"acme/tiny"`) ||
		!strings.Contains(body, `"version":"`+commit1+`","labels":[],"files":["config.json","onnx/model v1#.onnx"],"sizeBytes":`+strconv.Itoa(len(small)+len(big))) {
		t.Errorf("packages: %d %s", res.StatusCode, body)
	}

	w.after(89 * day)
	if line := w.sweep(t, ""); !strings.Contains(line, `"deleted":0,"kept":2`) {
		t.Errorf("inside the window: %s", line)
	}
	// One file is asked for on the last day, with a HEAD.
	w.get(t, "HEAD", files1+"config.json")
	w.exec(t, "update stored_file set accessed_at = to_timestamp($1) where accessed_at is not null", w.now.Load())
	w.after(2 * day)
	if line := w.sweep(t, `{"dryRun":true}`); !strings.Contains(line, `"condemned":1`) || len(w.stored(t)) != 2 {
		t.Errorf("dry run: %s", line)
	}
	if line := w.sweep(t, ""); !strings.Contains(line, `"deleted":1,"kept":1`) {
		t.Errorf("past the window: %s", line)
	}
	if left := w.stored(t); len(left) != 1 || left[0] != blob(small) {
		t.Errorf("left: %v", left)
	}
	// An evicted file comes back. A commit that only its tree was asked for
	// stays too.
	w.store(t, files1+bigName, big)
	w.fresh(t)
	w.after(91 * day)
	w.ok(t, api+"/tree/"+commit2+query)
	w.sweep(t, "")
	if left := w.stored(t); len(left) != 0 || w.count(t, "hf_commit") != 1 || w.count(t, "hf_file") != 0 || w.count(t, "hf_ref") != 0 || w.count(t, "hf_document") != 1 {
		t.Errorf("left: %v, %d commits, %d files", left, w.count(t, "hf_commit"), w.count(t, "hf_file"))
	}
}

func TestReadingATreeKeepsItsCommit(t *testing.T) {
	w := start(t)
	w.ok(t, api+"/tree/"+commit1+query)
	w.after(89 * day)
	w.ok(t, api+"/tree/"+commit1+query)
	w.after(2 * day)
	w.sweep(t, "")
	if n := w.count(t, "hf_document"); n != 1 {
		t.Errorf("%d documents", n)
	}
}

func TestAStoredFileKeepsItsCommit(t *testing.T) {
	w := start(t)
	w.ok(t, api+"/tree/"+commit1+query)
	w.store(t, files1+"config.json", small)
	// The file is read through another commit only.
	w.exec(t, "update hf_commit set accessed_at = to_timestamp($1)", w.now.Load()-int64(91*day/time.Second))
	w.sweep(t, "")
	if n := w.count(t, "hf_document"); n != 1 {
		t.Errorf("%d documents", n)
	}
}

func TestAPinnedModelStays(t *testing.T) {
	w := start(t, func(c *config.Config) {
		c.Mirror.EvictionHuggingFacePins = []string{model + "@" + commit1, "no pin"}
	})
	w.up.set(func() { w.up.bodies["other.txt"] = "other" })
	w.ok(t, api+"/tree/"+commit1+query)
	w.store(t, files1+"config.json", small)
	w.store(t, files1+bigName, big)
	// The other commit shares config.json and has a file of its own.
	w.store(t, root+model+"/resolve/"+commit2+"/config.json", small)
	w.store(t, root+model+"/resolve/"+commit2+"/other.txt", "other")
	w.fresh(t)
	w.after(400 * day)
	if line := w.sweep(t, ""); !strings.Contains(line, `"deleted":1,"kept":2,"pinned":2`) || !strings.Contains(line, `got \"no pin\"`) {
		t.Errorf("%s", line)
	}
	if left := w.stored(t); len(left) != 2 {
		t.Errorf("left: %v", left)
	}
	w.up.Close()
	w.ok(t, api+"/tree/"+commit1+query)
	w.ok(t, files1+"config.json")
	w.ok(t, files1+bigName)
	// Its document stays also when its files are gone.
	w.exec(t, "delete from stored_file")
	w.after(400 * day)
	w.sweep(t, "")
	if n := w.count(t, "hf_commit"); n != 1 {
		t.Errorf("%d commits", n)
	}
}

func TestTheGraceHoldsAYoungFile(t *testing.T) {
	w := start(t, func(c *config.Config) { c.Mirror.EvictionWindows["huggingface-proxy"] = time.Hour })
	w.store(t, files1+"config.json", small)
	w.fresh(t)
	w.after(6 * day)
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
	w.store(t, files1+"config.json", small)
	orphan := filepath.Join(w.Data, filepath.FromSlash(blob("orphan")))
	if err := os.MkdirAll(filepath.Dir(orphan), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(orphan, []byte("orphan"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-60 * day)
	if err := os.Chtimes(orphan, old, old); err != nil {
		t.Fatal(err)
	}
	res, body := w.Request(t, "POST", "/artifacts/api/gc/sweep", w.Idp.System(t), orphanPins)
	if res.StatusCode != 200 {
		t.Fatalf("%d %s", res.StatusCode, body)
	}
	if left := w.stored(t); len(left) != 1 || left[0] != blob(small) {
		t.Errorf("left: %v\n%s", left, body)
	}
}
