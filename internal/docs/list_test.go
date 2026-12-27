package docs_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/config"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/docs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/ingress"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

// A publish from a list of files that ci-baselines holds (qits-5507).

func startWithBlobs(t testing.TB, cfg func(*config.Config)) *testkit.Env {
	t.Helper()
	return testkit.Start(t, testkit.Options{
		Families: []app.Family{repositories.Family(), docs.Family(), blobs.Family()},
		Config:   cfg,
	})
}

func hashOf(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

func blobFile(env *testkit.Env, content string) string {
	id := hashOf(content)
	return filepath.Join(env.Data, "blobs", "ci-baselines", id[:2], id)
}

// store uploads each content as a baseline.
func storeBaselines(t testing.TB, env *testkit.Env, contents ...string) {
	t.Helper()
	ci := env.Idp.CIRun(t)
	for _, content := range contents {
		res, body := send(t, env, "POST", "/artifacts/api/repositories/ci-baselines/blobs", ci, []byte(content), map[string]string{
			"Content-Type": "text/html", "X-Artifacts-Meta-git.repository.name": "app", "X-Artifacts-Meta-qits.path": "x.html"})
		if res.StatusCode != 201 {
			t.Fatalf("storing a baseline: %d %s", res.StatusCode, body)
		}
	}
}

type listed struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// list is the body for a map of path to content, in path order.
func list(files map[string]string) []byte {
	entries := []listed{}
	for path, content := range files {
		entries = append(entries, listed{path, hashOf(content), int64(len(content))})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	raw, _ := json.Marshal(map[string]any{"files": entries})
	return raw
}

// hashOfSite is qits-release-service's DocsHash.
func hashOfSite(files map[string]string) string {
	lines := []string{}
	for path, content := range files {
		lines = append(lines, path+"\x00"+hashOf(content)+"\n")
	}
	sort.Strings(lines)
	return "sha256:" + hashOf(strings.Join(lines, ""))
}

func putList(t testing.TB, env *testkit.Env, name, version string, body []byte, headers map[string]string) (int, string) {
	t.Helper()
	all := map[string]string{"Content-Type": "application/json"}
	for k, v := range headers {
		all[k] = v
	}
	res, answer := send(t, env, "PUT", docs.Mount+"/docs/"+name+"/-/"+version, env.Idp.CIRun(t), body, all)
	return res.StatusCode, answer
}

// nothingPublished checks that no trace of a refused publish is left.
func nothingPublished(t testing.TB, env *testkit.Env) {
	t.Helper()
	var rows int
	if err := env.Pool.QueryRow(context.Background(), `SELECT (SELECT count(*) FROM docs_site) + (SELECT count(*) FROM docs_file) +
		(SELECT count(*) FROM stored_file WHERE repository = 'docs')`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Errorf("%d rows of a refused publish", rows)
	}
	if _, err := os.Stat(filepath.Join(env.Data, "docs", "docs")); !os.IsNotExist(err) {
		t.Errorf("a refused publish left a directory: %v", err)
	}
	if left := tempEntries(t, env); len(left) != 0 {
		t.Errorf("temp entries left: %v", left)
	}
}

var listedSite = map[string]string{
	"index.html":                       "<html>index</html>",
	"routes/[slug]/a page/loaded.html": "<html>loaded</html>",
	"routes/copy.html":                 "<html>loaded</html>",
	"assets/style.CSS":                 "<html>style</html>",
	"assets/data.json":                 "<html>json</html>",
	".nojekyll":                        "<html>dot</html>",
	"no-extension":                     "<html>none</html>",
}

func contentsOf(files map[string]string) []string {
	var out []string
	for _, content := range files {
		out = append(out, content)
	}
	return out
}

func TestAListPublishesWhatATarballPublishes(t *testing.T) {
	env := startWithBlobs(t, nil)
	storeBaselines(t, env, contentsOf(listedSite)...)
	hash := hashOfSite(listedSite)
	packed := publish(t, env, "packed", "1.0", site(t, listedSite), map[string]string{"content.hash": hash, "git.commit.hash": "abc"})
	status, receipt := putList(t, env, "listed", "1.0", list(listedSite), map[string]string{
		"Content-Type": "application/json; charset=utf-8", "X-Artifacts-Meta-content.hash": hash, "X-Artifacts-Meta-git.commit.hash": "abc"})
	if status != 201 {
		t.Fatalf("the list: %d %s", status, receipt)
	}
	same := func(what, a, b string) {
		t.Helper()
		a = instantRE.ReplaceAllString(strings.Replace(a, `"name":"packed"`, `"name":"listed"`, 1), "")
		if b = instantRE.ReplaceAllString(b, ""); a != b {
			t.Errorf("%s:\n%s\n%s", what, a, b)
		}
	}
	same("the receipts", packed, receipt)
	agent := env.Idp.Agent(t)
	_, a := send(t, env, "GET", "/artifacts/docs/docs/packed/-/1.0", agent, nil, nil)
	_, b := send(t, env, "GET", "/artifacts/docs/docs/listed/-/1.0", agent, nil, nil)
	same("the documents", a, b)

	rows := func(name string) []docs.File {
		t.Helper()
		out, err := docs.Files(t.Context(), env.Pool, "docs", name, "1.0")
		if err != nil || len(out) != len(listedSite) {
			t.Fatalf("%s: %d files, %v", name, len(out), err)
		}
		return out
	}
	if a, b := rows("packed"), rows("listed"); !reflect.DeepEqual(a, b) {
		t.Errorf("the file rows:\n%+v\n%+v", a, b)
	}
	stored := func(name string) (out []string) {
		t.Helper()
		found, err := env.Pool.Query(t.Context(), `SELECT concat_ws('|', substr(path, length($1) + 1), size_bytes, sha256, content_type, published_by, source, sha1, md5, meta)
			FROM stored_file WHERE path LIKE $1 || '%' ORDER BY path`, "docs/docs/"+name+"/-/1.0/")
		if err == nil {
			out, err = pgx.CollectRows(found, pgx.RowTo[string])
		}
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if a, b := stored("packed"), stored("listed"); len(b) != len(listedSite) || !reflect.DeepEqual(a, b) {
		t.Errorf("the stored rows:\n%v\n%v", a, b)
	}

	for path, content := range listedSite {
		escaped := strings.NewReplacer(" ", "%20", "[", "%5B", "]", "%5D").Replace(path)
		one, bodyOne := send(t, env, "GET", "/artifacts/docs/docs/packed/-/1.0/"+escaped, agent, nil, nil)
		two, bodyTwo := send(t, env, "GET", "/artifacts/docs/docs/listed/-/1.0/"+escaped, agent, nil, nil)
		if one.StatusCode != 200 || two.StatusCode != 200 || bodyOne != content || bodyTwo != content {
			t.Errorf("%s: %d %q, %d %q", path, one.StatusCode, bodyOne, two.StatusCode, bodyTwo)
		}
		for _, h := range []string{"Content-Type", "ETag", "Content-Length", "Cache-Control"} {
			if one.Header.Get(h) != two.Header.Get(h) || two.Header.Get(h) == "" {
				t.Errorf("%s: %s is %q and %q", path, h, one.Header.Get(h), two.Header.Get(h))
			}
		}
		blob, err := os.Stat(blobFile(env, content))
		if err != nil {
			t.Fatal(err)
		}
		file, err := os.Stat(filepath.Join(env.Data, "docs", "docs", "listed", "-", "1.0", path))
		if err != nil || !os.SameFile(blob, file) {
			t.Errorf("%s is not a link to its blob: %v", path, err)
		}
	}
	if left := tempEntries(t, env); len(left) != 0 {
		t.Errorf("temp entries left: %v", left)
	}

	// The version is taken for both kinds of body, also once its blobs are gone.
	if _, err := blobs.Delete(t.Context(), env.Deps, "ci-baselines", hashOf(listedSite["index.html"])); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"packed", "listed"} {
		want := "version 1.0 of " + name + " is already published (7 files); docs versions are immutable — publish a new version"
		if status, body := putList(t, env, name, "1.0", list(listedSite), nil); status != 409 || body != want {
			t.Errorf("%s again: %d %s", name, status, body)
		}
	}
}

func TestAListWithMissingBlobs(t *testing.T) {
	env := startWithBlobs(t, nil)
	storeBaselines(t, env, "<html>held")
	want := []string{hashOf("<html>a"), hashOf("<html>b")}
	sort.Strings(want)
	status, body := putList(t, env, "site", "1.0", list(map[string]string{"held.html": "<html>held", "a.html": "<html>a", "a2.html": "<html>a", "b.html": "<html>b"}), nil)
	if status != 422 || body != fmt.Sprintf(`{"message":"ci-baselines lacks 2 of the listed blobs; nothing was published","missing":["%s","%s"]}`, want[0], want[1]) {
		t.Errorf("%d %s", status, body)
	}
	nothingPublished(t, env)
	// A list takes from ci-baselines only: the bytes in another repository do not count.
	publish(t, env, "other", "1.0", site(t, map[string]string{"a.html": "<html>a"}), nil)
	if status, body := putList(t, env, "site", "1.0", list(map[string]string{"a.html": "<html>a"}), nil); status != 422 || !strings.Contains(body, hashOf("<html>a")) {
		t.Errorf("%d %s", status, body)
	}
}

func TestARefusedList(t *testing.T) {
	const page = "<html>page"
	env := startWithBlobs(t, func(c *config.Config) { c.Limits.Docs = 100 })
	storeBaselines(t, env, page)
	id := hashOf(page)
	file := func(path string) string { return fmt.Sprintf(`{"path":%q,"sha256":%q,"size":10}`, path, id) }
	of := func(files ...string) string { return `{"files":[` + strings.Join(files, ",") + `]}` }
	many := make([]string, 20001)
	for i := range many {
		many[i] = fmt.Sprintf(`{"path":"f%d","sha256":%q,"size":0}`, i, id)
	}
	const unreadable = `the body is not a file list {"files":[{"path","sha256","size"}]}: `
	for _, c := range []struct {
		name, body string
		status     int
		want       string // the answer starts with it
	}{
		{"no body", ``, 400, unreadable + "unexpected EOF"},
		{"no JSON", `files`, 400, unreadable},
		{"an array", `[]`, 400, unreadable + "found [, want {"},
		{"another member", `{"repository":"x"}`, 400, unreadable + "found repository, want files"},
		{"a member after the files", `{"files":[` + file("a") + `],"more":1}`, 400, unreadable + "found more, want }"},
		{"no list", `{"files":null}`, 400, unreadable},
		{"cut short", `{"files":[` + file("a"), 400, unreadable},
		{"cut short after the list", `{"files":[` + file("a") + `]`, 400, unreadable + "unexpected EOF"},
		{"two documents", of(file("a")) + `{}`, 400, unreadable + "there is more after the list"},
		{"rubbish after the list", of(file("a")) + `?`, 400, unreadable},
		{"an unknown field", `{"files":[{"path":"a","sha256":"` + id + `","size":10,"mode":1}]}`, 400, unreadable + `json: unknown field "mode"`},
		{"an empty list", of(), 400, "the file list is empty — nothing to publish"},
		{"an absolute path", of(file("/a")), 400, "the bundle carries an absolute path: /a"},
		{"a traversing path", of(file("a/../../b")), 400, "the bundle carries a traversing path: a/../../b"},
		{"a backslash traversal", of(file(`..\b`)), 400, `the bundle carries a traversing path: ..\b`},
		{"an empty path", of(file("")), 400, "the bundle carries a path this store cannot keep as a file: "},
		{"no path", `{"files":[{"sha256":"` + id + `","size":10}]}`, 400, "the bundle carries a path this store cannot keep as a file: "},
		{"the root", of(file("./")), 400, "the bundle carries a path this store cannot keep as a file: ./"},
		{"an empty segment", of(file("a//b")), 400, "the bundle carries a path this store cannot keep as a file: a//b"},
		{"a control character", of(`{"path":"a\u0000b","sha256":"` + id + `","size":10}`), 400, "the bundle carries a path this store cannot keep as a file: "},
		{"a long segment", of(file(strings.Repeat("x", 256))), 400, "the bundle carries a path this store cannot keep as a file: "},
		{"a path twice", of(file("a"), file("a")), 400, "the bundle carries 'a' more than once"},
		{"a path twice, spelled differently", of(file("a/b"), file(`./a\b`)), 400, "the bundle carries 'a/b' more than once"},
		{"a file and a directory", of(file("a/b/c"), file("a")), 400, "the bundle carries a path this store cannot keep as a file: a/b/c"},
		{"too many files", of(many...), 400, "the bundle carries more than 20000 files"},
		{"a short hash", `{"files":[{"path":"a","sha256":"abc","size":10}]}`, 400, "the sha256 of 'a' is not 64 lower-case hex digits"},
		{"an upper-case hash", `{"files":[{"path":"a","sha256":"` + strings.ToUpper(id) + `","size":10}]}`, 400, "the sha256 of 'a' is not"},
		{"no size", `{"files":[{"path":"a","sha256":"` + id + `"}]}`, 400, "'a' has no valid size"},
		{"a negative size", `{"files":[{"path":"a","sha256":"` + id + `","size":-1}]}`, 400, "'a' has no valid size"},
		{"another size", `{"files":[{"path":"a","sha256":"` + id + `","size":11}]}`, 400, "'a' is listed with 11 bytes, but its blob has 10"},
		{"over the bundle cap", `{"files":[` + file("a") + `,{"path":"b","sha256":"` + id + `","size":9223372036854775807}]}`, 413,
			"the bundle exceeds the docs bundle cap of 100 bytes uncompressed (qits.artifacts.docs.max-bundle-size); it passed the cap at 'b', file 2"},
		{"over the cap of the body", of(file("a")) + strings.Repeat(" ", 16<<20), 413, "the file list is over its cap of 16777216 bytes"},
	} {
		t.Run(c.name, func(t *testing.T) {
			status, body := putList(t, env, "site", "1.0", []byte(c.body), nil)
			if status != c.status || !strings.HasPrefix(body, c.want) || strings.Contains(body, "\n") {
				t.Errorf("%d %.300q, want %d %q", status, body, c.status, c.want)
			}
		})
	}
	files := map[string]string{"a": page}
	for _, sent := range []string{"sha256:" + strings.Repeat("0", 64), strings.TrimPrefix(hashOfSite(files), "sha256:")} {
		want := "the content.hash sent is " + sent + ", but the listed files have " + hashOfSite(files)
		if status, body := putList(t, env, "site", "1.0", list(files), map[string]string{"X-Artifacts-Meta-content.hash": sent}); status != 400 || body != want {
			t.Errorf("another content hash: %d %s", status, body)
		}
	}
	res, body := send(t, env, "PUT", docs.Mount+"/docs/site/-/1.0", env.Idp.Admin(t), list(files), map[string]string{"Content-Type": "application/json"})
	if res.StatusCode != 403 {
		t.Errorf("an admin: %d %s", res.StatusCode, body)
	}
	if status, _ := putList(t, env, "site", "1.0", list(files), map[string]string{"X-Artifacts-Meta-k": strings.Repeat("v", 4001)}); status != 400 {
		t.Errorf("a metadata value that is too long: %d", status)
	}
	nothingPublished(t, env)
}

// 20000 files fit, and all of them may be one blob.
func TestAListOfTheMostFiles(t *testing.T) {
	const page = "<html>page"
	env := startWithBlobs(t, nil)
	storeBaselines(t, env, page)
	files := map[string]string{}
	for i := range 20000 {
		files[fmt.Sprintf("src/app/routes/projects/[slug]/repositories/project-repositories-%05d.page.browser.spec.ts/loaded-desktop.html", i)] = page
	}
	if status, body := putList(t, env, "site", "1.0", list(files), nil); status != 201 || !strings.Contains(body, `"fileCount":20000,"totalBytes":200000`) {
		t.Errorf("%d %s", status, body)
	}
}

// The service's own ceiling keeps its bare 413 (a chunked body).
func TestAListOverTheGlobalCeiling(t *testing.T) {
	env := startWithBlobs(t, func(c *config.Config) { c.Limits.Body = 1000 })
	req, err := http.NewRequest("PUT", env.URL+docs.Mount+"/docs/site/-/1.0", struct{ *strings.Reader }{strings.NewReader(`{"files":[` + strings.Repeat(" ", 5000))})
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+env.Idp.CIRun(t))
	req.Header.Set("Content-Type", "application/json")
	if res, body := env.Do(t, req); res.StatusCode != 413 || body != "" {
		t.Errorf("%d %q", res.StatusCode, body)
	}
	nothingPublished(t, env)
}

func TestDeletingABaselineOrAVersionLeavesTheOther(t *testing.T) {
	env := startWithBlobs(t, nil)
	agent := env.Idp.Agent(t)
	files := map[string]string{"a.html": "<html>a", "b.html": "<html>b"}
	storeBaselines(t, env, contentsOf(files)...)
	for _, version := range []string{"1.0", "2.0"} {
		if status, body := putList(t, env, "site", version, list(files), nil); status != 201 {
			t.Fatalf("%d %s", status, body)
		}
	}
	read := func(path, want string) {
		t.Helper()
		if res, body := send(t, env, "GET", path, agent, nil, nil); res.StatusCode != 200 || body != want {
			t.Errorf("%s: %d %q", path, res.StatusCode, body)
		}
	}
	if gone, err := docs.Delete(t.Context(), env.Deps, "docs", "site", "1.0"); !gone || err != nil {
		t.Fatal(gone, err)
	}
	read("/artifacts/api/repositories/ci-baselines/blobs/"+hashOf("<html>a"), "<html>a")
	read("/artifacts/docs/docs/site/-/2.0/a.html", "<html>a")
	if gone, err := blobs.Delete(t.Context(), env.Deps, "ci-baselines", hashOf("<html>a")); !gone || err != nil {
		t.Fatal(gone, err)
	}
	if _, err := os.Stat(blobFile(env, "<html>a")); !os.IsNotExist(err) {
		t.Errorf("the baseline is still there: %v", err)
	}
	read("/artifacts/docs/docs/site/-/2.0/a.html", "<html>a")
	read("/docs/site/-/2.0/a.html", "<html>a")
}

// hookedDB runs after once the look-up of the blobs has been read, or fails it.
type hookedDB struct {
	app.DB
	after func()
	fail  error
}

func (h hookedDB) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if !strings.Contains(sql, "BlobsFiles") {
		return h.DB.Query(ctx, sql, args...)
	}
	if h.fail != nil {
		return nil, h.fail
	}
	rows, err := h.DB.Query(ctx, sql, args...)
	return &hookedRows{Rows: rows, after: h.after}, err
}

type hookedRows struct {
	pgx.Rows
	after func()
	once  sync.Once
}

func (r *hookedRows) Close() {
	r.Rows.Close()
	r.once.Do(r.after)
}

// second is the service again on the same volume and database, as the other
// process of a deploy, with its own database handle.
func second(t testing.TB, env *testkit.Env, db app.DB) http.Handler {
	t.Helper()
	volume, err := blobfs.Open(env.Data)
	if err != nil {
		t.Fatal(err)
	}
	other := *env.Deps
	other.DB, other.Volume, other.Files = db, volume, &files.Files{Volume: volume, DB: env.Pool}
	other.Guard = &ingress.PublishGuard{}
	mux := http.NewServeMux()
	docs.Register(mux, &other)
	return mux
}

func direct(h http.Handler, version string, body []byte, contentType string) (int, string) {
	req, _ := http.NewRequest("PUT", docs.Mount+"/docs/site/-/"+version, bytes.NewReader(body))
	req.Header.Set("Content-Type", contentType)
	rec := newRecorder()
	h.ServeHTTP(rec, req)
	return rec.status, rec.body.String()
}

func TestABlobDeletedBetweenTheLookUpAndTheLink(t *testing.T) {
	env := startWithBlobs(t, nil)
	files := map[string]string{"a.html": "<html>a", "b.html": "<html>b", "c.html": "<html>c", "c2.html": "<html>c"}
	storeBaselines(t, env, contentsOf(files)...)
	ran := false
	h := second(t, env, hookedDB{DB: env.Deps.DB, after: func() {
		ran = true
		for _, content := range []string{"<html>b", "<html>c"} {
			if gone, err := blobs.Delete(context.Background(), env.Deps, "ci-baselines", hashOf(content)); !gone || err != nil {
				t.Errorf("deleting a blob: %v %v", gone, err)
			}
		}
	}})
	status, body := direct(h, "1.0", list(files), "application/json")
	var answer struct{ Missing []string }
	want := []string{hashOf("<html>b"), hashOf("<html>c")}
	sort.Strings(want)
	if err := json.Unmarshal([]byte(body), &answer); !ran || status != 422 || err != nil || !reflect.DeepEqual(answer.Missing, want) {
		t.Errorf("ran %v: %d %s", ran, status, body)
	}
	nothingPublished(t, env)
	// With the blobs back, the same publish goes through.
	storeBaselines(t, env, "<html>b", "<html>c")
	if status, body := putList(t, env, "site", "1.0", list(files), nil); status != 201 {
		t.Errorf("again: %d %s", status, body)
	}
}

func TestAListWhenTheStoreFails(t *testing.T) {
	env := startWithBlobs(t, nil)
	files := map[string]string{"a.html": "<html>a"}
	storeBaselines(t, env, "<html>a")
	h := second(t, env, hookedDB{DB: env.Deps.DB, fail: errors.New("no database")})
	if status, body := direct(h, "1.0", list(files), "application/json"); status != 500 || body != "internal docs repository error" {
		t.Errorf("the look-up: %d %s", status, body)
	}
	nothingPublished(t, env)
	// The temp directory goes away under the publish.
	h = second(t, env, hookedDB{DB: env.Deps.DB, after: func() {
		for _, name := range tempEntries(t, env) {
			_ = os.RemoveAll(filepath.Join(env.Data, ".tmp", name))
		}
		_ = os.Remove(filepath.Join(env.Data, ".tmp"))
		_ = os.WriteFile(filepath.Join(env.Data, ".tmp"), nil, 0o600)
	}})
	if status, body := direct(h, "1.0", list(files), "application/json"); status != 500 {
		t.Errorf("the link: %d %s", status, body)
	}
	_ = os.Remove(filepath.Join(env.Data, ".tmp"))
	_ = os.Mkdir(filepath.Join(env.Data, ".tmp"), 0o755)
	nothingPublished(t, env)
}

// Lists and tarballs of one version at the same moment, on two processes:
// one wins whole.
func TestTwoWritersWithLists(t *testing.T) {
	env := startWithBlobs(t, nil)
	h := second(t, env, env.Deps.DB)
	const writers = 6
	sites := make([]map[string]string, writers)
	for i := range sites {
		content := fmt.Sprint("<html>writer ", i)
		storeBaselines(t, env, content)
		sites[i] = map[string]string{"index.html": content}
		for f := range 20 {
			sites[i][fmt.Sprintf("w%d/f%d.html", i, f)] = content
		}
	}
	for round := range 5 {
		version := fmt.Sprintf("1.%d", round)
		statuses, bodies := make([]int, writers), make([]string, writers)
		var wg sync.WaitGroup
		for i := range writers {
			body, contentType := list(sites[i]), "application/json"
			if i%3 == 2 {
				body, contentType = site(t, sites[i]), "application/gzip"
			}
			wg.Go(func() {
				if i%2 == 0 {
					statuses[i], bodies[i] = putList(t, env, "site", version, body, map[string]string{"Content-Type": contentType})
				} else {
					statuses[i], bodies[i] = direct(h, version, body, contentType)
				}
			})
		}
		wg.Wait()
		winner := -1
		for i, status := range statuses {
			if status == 201 && winner < 0 {
				winner = i
			} else if status != 409 || !strings.Contains(bodies[i], "already published (21 files)") {
				t.Errorf("round %d, writer %d: %d %s", round, i, status, bodies[i])
			}
		}
		if winner < 0 {
			t.Fatalf("round %d: nobody won: %v", round, statuses)
		}
		got := map[string]string{}
		root := filepath.Join(env.Data, "docs", "docs", "site", "-", version)
		_ = filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
			if err == nil && info.Mode().IsRegular() {
				raw, _ := os.ReadFile(path)
				rel, _ := filepath.Rel(root, path)
				got[rel] = string(raw)
			}
			return err
		})
		rows, err := docs.Files(t.Context(), env.Pool, "docs", "site", version)
		if err != nil || len(rows) != 21 || !reflect.DeepEqual(got, sites[winner]) {
			t.Errorf("round %d: %d rows, %v, files %v", round, len(rows), err, got)
		}
	}
	if left := tempEntries(t, env); len(left) != 0 {
		t.Errorf("temp entries left: %v", left)
	}
}
