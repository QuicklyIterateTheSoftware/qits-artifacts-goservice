package docs_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/config"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/docs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/ingress"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

const textPlain = "text/plain; charset=utf-8"

// tempEntries lists what is left in the volume's temp directory.
func tempEntries(t testing.TB, env *testkit.Env) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(env.Data, ".tmp"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// The routes that are not a read or a publish, and who may call.
func TestRoutes(t *testing.T) {
	env := start(t, nil)
	agent, ci := env.Idp.Agent(t), env.Idp.CIRun(t)
	publish(t, env, "@qits/ui-components", "1.0", site(t, map[string]string{"index.html": "hi"}), nil)

	for _, c := range []struct {
		method, path string
		status       int
		body         string
	}{
		{"DELETE", "/artifacts/docs/docs/site/-/1.0", 405, "this docs repository does not implement delete"},
		{"DELETE", "/artifacts/docs/docs", 405, "this docs repository does not implement delete"},
		{"DELETE", "/artifacts/docs", 405, "this docs repository does not implement delete"},
		{"GET", "/artifacts/docs", 404, "not a route this docs repository serves: /artifacts/docs"},
		{"GET", "/artifacts/docs/", 404, "not a route this docs repository serves: /artifacts/docs/"},
		{"POST", "/artifacts/docs/docs/site/-/1.0", 404, "not a route this docs repository serves: /artifacts/docs/docs/site/-/1.0"},
		{"GET", "/artifacts/docs/docs/site/-/", 404, "not a route this docs repository serves: /artifacts/docs/docs/site/-/"},
		{"GET", "/artifacts/docs/docs/-/-/1.0", 404, "not a route this docs repository serves: /artifacts/docs/docs/-/-/1.0"},
		{"GET", "/artifacts/docs/docs/a/b/c/d/e", 404, "not a route this docs repository serves: /artifacts/docs/docs/a/b/c/d/e"},
		{"GET", "/artifacts/docs/Docs", 404, "not a route this docs repository serves: /artifacts/docs/Docs"},
		// Every route checks the repository row first.
		{"GET", "/artifacts/docs/nope", 404, `no such docs repository 'nope'; create it with PUT /artifacts/api/repositories/nope {"type":"docs"}`},
		{"GET", "/artifacts/docs/maven/site", 404, `no such docs repository 'maven'; create it with PUT /artifacts/api/repositories/maven {"type":"docs"}`},
		{"GET", "/artifacts/docs/nope/site/-/1.0/index.html", 404, `no such docs repository 'nope'; create it with PUT /artifacts/api/repositories/nope {"type":"docs"}`},
		// Unknown things inside the repository.
		{"GET", "/artifacts/docs/docs/@userflows%2fqits-artifacts", 404, "no such docs site: @userflows/qits-artifacts"},
		{"GET", "/artifacts/docs/docs/site?meta.git.branch.name=main", 404, "no such docs site: site"},
		{"GET", "/artifacts/docs/docs/site/-/1.0", 404, "no such docs version: site@1.0"},
		{"GET", "/artifacts/docs/docs/site/-/1.0/index.html", 404, "no such file in site@1.0: index.html"},
		{"GET", "/artifacts/docs/docs/@qits/ui-components/-/1.0/Index.html", 404, "no such file in @qits/ui-components@1.0: Index.html"},
		{"GET", "/artifacts/docs/docs/@qits/ui-components/-/1.0/a%20b/c.html", 404, "no such file in @qits/ui-components@1.0: a b/c.html"},
	} {
		res, body := send(t, env, c.method, c.path, agent, nil, nil)
		if res.StatusCode != c.status || body != c.body || res.Header.Get("Content-Type") != textPlain {
			t.Errorf("%s %s: %d %q (%s), want %d %q", c.method, c.path, res.StatusCode, body, res.Header.Get("Content-Type"), c.status, c.body)
		}
	}
	// HEAD exists only on a file: on a version it is the catch-all.
	if res, _ := send(t, env, "HEAD", "/artifacts/docs/docs/@qits/ui-components/-/1.0", agent, nil, nil); res.StatusCode != 404 {
		t.Errorf("HEAD of a version: %d", res.StatusCode)
	}
	// Both spellings of a scoped name name the same site.
	for _, spelling := range []string{"@qits/ui-components", "@qits%2fui-components", "@qits%2Fui-components", "%40qits/ui-components"} {
		res, body := send(t, env, "GET", "/artifacts/docs/docs/"+spelling+"/-/1.0/index.html", agent, nil, nil)
		if res.StatusCode != 200 || body != "hi" {
			t.Errorf("the spelling %s: %d %q", spelling, res.StatusCode, body)
		}
		if res, body := send(t, env, "GET", "/artifacts/docs/docs/"+spelling, agent, nil, nil); res.StatusCode != 200 || !strings.HasPrefix(body, `{"name":"@qits/ui-components","versions":[`) {
			t.Errorf("the versions by the spelling %s: %d %q", spelling, res.StatusCode, body)
		}
	}
	// The shared gate refuses an escaped slash that is not "@scope%2fname"
	// before this family sees it. The Java service takes this spelling.
	res, body := send(t, env, "GET", "/artifacts/docs/docs/%40qits%2Fui-components", agent, nil, nil)
	t.Logf("the spelling %%40qits%%2Fui-components: %d %q", res.StatusCode, body)

	// Only a CI run publishes; the refusal is plain text with a newline.
	bundle := site(t, map[string]string{"index.html": "x"})
	for name, bearer := range map[string]string{"an agent": agent, "an admin": env.Idp.Admin(t), "a service": env.Idp.System(t)} {
		res, body := send(t, env, "PUT", "/artifacts/docs/docs/site/-/1.0", bearer, bundle, nil)
		if res.StatusCode != 403 || !strings.HasPrefix(body, "only a CI run publishes; ") || !strings.HasSuffix(body, "\n") || res.Header.Get("Content-Type") != textPlain {
			t.Errorf("%s published: %d %q", name, res.StatusCode, body)
		}
	}
	if res, _ := send(t, env, "PUT", "/artifacts/docs/docs/site/-/1.0", "", bundle, nil); res.StatusCode != 401 {
		t.Errorf("a publish without a credential: %d", res.StatusCode)
	}
	// A refused publish on a path that is no route is judged by the guard first.
	if res, _ := send(t, env, "PUT", "/artifacts/docs/docs/site", agent, bundle, nil); res.StatusCode != 403 {
		t.Errorf("a PUT on a path that is no route, by an agent: %d", res.StatusCode)
	}
	if res, body := send(t, env, "PUT", "/artifacts/docs/docs/site", ci, bundle, nil); res.StatusCode != 404 || body != "not a route this docs repository serves: /artifacts/docs/docs/site" {
		t.Errorf("a PUT on a path that is no route, by a CI run: %d %q", res.StatusCode, body)
	}
	if res, body := send(t, env, "PUT", "/artifacts/docs/nope/site/-/1.0", ci, bundle, nil); res.StatusCode != 404 || !strings.HasPrefix(body, "no such docs repository 'nope'") {
		t.Errorf("a publish to an unknown repository: %d %q", res.StatusCode, body)
	}
	if res, _ := send(t, env, "GET", "/artifacts/docs/docs/site/-/1.0", "", nil, nil); res.StatusCode != 401 {
		t.Errorf("a read without a credential: %d", res.StatusCode)
	}
	if _, found := mustVersions(t, env)["site@1.0"]; found {
		t.Error("a refused publish stored a version")
	}
}

func mustVersions(t testing.TB, env *testkit.Env) map[string]docs.Version {
	t.Helper()
	list, err := docs.Versions(context.Background(), env.Pool, "docs")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]docs.Version{}
	for _, v := range list {
		out[v.Name+"@"+v.Version] = v
	}
	return out
}

// Every rule of a publish, with the Java service's sentences.
func TestPublishRules(t *testing.T) {
	env := start(t, func(c *config.Config) { c.Limits.Docs = 100 })
	ci := env.Idp.CIRun(t)
	put := func(version string, body []byte, headers map[string]string) (*http.Response, string) {
		return send(t, env, "PUT", "/artifacts/docs/docs/site/-/"+version, ci, body, headers)
	}
	good := site(t, map[string]string{"index.html": "<h1>hi</h1>", "assets/app.js": "1", "assets/app.css": "2"})

	// The receipt: key order, no metadata key when there is none.
	res, body := put("1.0", good, nil)
	if res.StatusCode != 201 || res.Header.Get("Content-Type") != "application/json; charset=utf-8" ||
		!regexp.MustCompile(`^\{"name":"site","version":"1\.0","fileCount":3,"totalBytes":13,"publishedAt":"20\d\d-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d{3}|\.\d{6})?Z"\}$`).MatchString(body) {
		t.Fatalf("the receipt: %d %s", res.StatusCode, body)
	}
	if res.Header.Get("Content-Length") != fmt.Sprint(len(body)) {
		t.Errorf("Content-Length %s for %d bytes", res.Header.Get("Content-Length"), len(body))
	}
	// A version is immutable: the same bytes again, other bytes, other metadata.
	const taken = "version 1.0 of site is already published (3 files); docs versions are immutable — publish a new version"
	for name, again := range map[string][]byte{"the same bytes": good, "other bytes": site(t, map[string]string{"other.html": "x"})} {
		if res, body := put("1.0", again, map[string]string{"X-Artifacts-Meta-git.branch.name": "main"}); res.StatusCode != 409 || body != taken || res.Header.Get("Content-Type") != textPlain {
			t.Errorf("%s again: %d %q", name, res.StatusCode, body)
		}
	}
	if v := mustVersions(t, env)["site@1.0"]; v.FileCount != 3 || v.Meta != nil || v.PublishedBy != "ci-run-1" || v.Source != files.SourcePublish {
		t.Errorf("the stored version changed: %+v", v)
	}

	var many []entry
	for i := 0; i < 33; i++ {
		many = append(many, entry{name: fmt.Sprintf("f%d", i)})
	}
	keys33 := map[string]string{}
	for i := 0; i < 33; i++ {
		keys33[fmt.Sprintf("X-Artifacts-Meta-k%d", i)] = "v"
	}
	longKey := strings.Repeat("k", 256)
	gz := func(raw string) []byte {
		var b bytes.Buffer
		w := gzip.NewWriter(&b)
		_, _ = w.Write([]byte(raw))
		_ = w.Close()
		return b.Bytes()
	}
	for _, c := range []struct {
		name    string
		body    []byte
		headers map[string]string
		status  int
		want    string // the whole body, or its start when it ends in "…"
	}{
		{"an empty body", []byte{}, nil, 400, "an empty body is not a docs bundle"},
		{"not gzip", []byte("this is not an archive"), nil, 400, "the bundle is not a readable .tar.gz: …"},
		{"gzip of something that is no tar", gz(strings.Repeat("no tar at all ", 100)), nil, 400, "the bundle is not a readable .tar.gz: …"},
		{"a cut archive", good[:len(good)/2], nil, 400, "the bundle is not a readable .tar.gz: …"},
		{"only directories", tarball(t, entry{name: "./", typeflag: tar.TypeDir}, entry{name: "assets/", typeflag: tar.TypeDir}), nil, 400,
			"the bundle for site@2.0 carries no files — nothing to publish"},
		{"an empty archive", tarball(t), nil, 400, "the bundle for site@2.0 carries no files — nothing to publish"},
		{"an absolute path", tarball(t, entry{name: "/etc/passwd", body: "x"}), nil, 400, "the bundle carries an absolute path: /etc/passwd"},
		{"a traversing path", tarball(t, entry{name: "a/../../etc/passwd", body: "x"}), nil, 400, "the bundle carries a traversing path: a/../../etc/passwd"},
		{"a traversing path behind ./", tarball(t, entry{name: "./../x", body: "x"}), nil, 400, "the bundle carries a traversing path: ./../x"},
		{"a traversing path with backslashes", tarball(t, entry{name: `a\..\..\x`, body: "x"}), nil, 400, `the bundle carries a traversing path: a\..\..\x`},
		{"the same path twice", tarball(t, entry{name: "./index.html", body: "a"}, entry{name: "index.html", body: "b"}), nil, 400, "the bundle carries 'index.html' more than once"},
		{"over the bundle cap", tarball(t, entry{name: "a.txt", body: strings.Repeat("a", 60)}, entry{name: "b.txt", body: strings.Repeat("b", 41)}), nil, 413,
			"the bundle exceeds the docs bundle cap of 100 bytes uncompressed (qits.artifacts.docs.max-bundle-size); it passed the cap at 'b.txt', file 2"},
		{"one file over the cap", tarball(t, entry{name: "big.bin", body: strings.Repeat("a", 101)}), nil, 413,
			"the bundle exceeds the docs bundle cap of 100 bytes uncompressed (qits.artifacts.docs.max-bundle-size); it passed the cap at 'big.bin', file 1"},
		{"more than 32 metadata keys", good, keys33, 400, "more than 32 metadata keys"},
		{"a metadata key over 255 characters", good, map[string]string{"X-Artifacts-Meta-" + longKey: "v"}, 400, "metadata key longer than 255 characters: " + longKey},
		{"a metadata value over 4000 characters", good, map[string]string{"X-Artifacts-Meta-note": strings.Repeat("v", 4001)}, 400, "metadata value for 'note' longer than 4000 characters"},
		// Paths the Java service keeps as rows and a volume cannot keep as files.
		{"a file and a directory of one name", tarball(t, entry{name: "a", body: "x"}, entry{name: "a/b", body: "y"}), nil, 400, "the bundle carries a path this store cannot keep as a file: a/b"},
		{"an empty path segment", tarball(t, entry{name: "a//b", body: "x"}), nil, 400, "the bundle carries a path this store cannot keep as a file: a//b"},
		{"a control character", tarball(t, entry{name: "a\x01b", body: "x"}), nil, 400, "the bundle carries a path this store cannot keep as a file: a\x01b"},
	} {
		res, body := put("2.0", c.body, c.headers)
		ok := body == c.want
		if prefix, cut := strings.CutSuffix(c.want, "…"); cut {
			ok = strings.HasPrefix(body, prefix) && len(body) > len(prefix)
		}
		if res.StatusCode != c.status || !ok || res.Header.Get("Content-Type") != textPlain {
			t.Errorf("%s: %d %q, want %d %q", c.name, res.StatusCode, body, c.status, c.want)
		}
		if res.Header.Get("Connection") != "close" && !res.Close {
			t.Errorf("%s: the refusal does not close the connection", c.name)
		}
	}
	// Exactly the cap passes: the cap is on the unpacked total.
	if res, body := put("2.0", tarball(t, entry{name: "a.txt", body: strings.Repeat("a", 60)}, entry{name: "b.txt", body: strings.Repeat("b", 40)}), nil); res.StatusCode != 201 {
		t.Errorf("a bundle of exactly the cap: %d %s", res.StatusCode, body)
	}
	// No refused publish left anything: no version, no file, no temp entry.
	versions := mustVersions(t, env)
	if len(versions) != 2 {
		t.Errorf("versions after the refusals: %v", versions)
	}
	if left := tempEntries(t, env); len(left) != 0 {
		t.Errorf("temp entries left: %v", left)
	}
}

// The two kinds of 413: the global ceiling answers with no body, for a
// declared length and for a chunked body; the bundle cap answers a sentence.
func TestTheGlobalCeiling(t *testing.T) {
	env := start(t, func(c *config.Config) { c.Limits.Body = 4096 })
	ci := env.Idp.CIRun(t)
	big := make([]byte, 8192)
	res, body := send(t, env, "PUT", "/artifacts/docs/docs/site/-/1.0", ci, big, nil)
	if res.StatusCode != 413 || body != "" {
		t.Errorf("a declared length over the ceiling: %d %q", res.StatusCode, body)
	}
	// Chunked: the length is not declared, the read passes the ceiling.
	// Random-looking bytes would fail as "not gzip" first, so send a real,
	// long archive.
	var files []entry
	for i := 0; i < 64; i++ {
		files = append(files, entry{name: fmt.Sprintf("f%d.bin", i), body: strings.Repeat(fmt.Sprint(i, "-"), 4000)})
	}
	archive := incompressible(t, files)
	req, _ := http.NewRequest("PUT", env.URL+"/artifacts/docs/docs/site/-/1.0", io.NopCloser(bytes.NewReader(archive)))
	req.Header.Set("Authorization", "Bearer "+ci)
	res, body = env.Do(t, req)
	if res.StatusCode != 413 || body != "" {
		t.Errorf("a chunked body over the ceiling: %d %q", res.StatusCode, body)
	}
	if len(mustVersions(t, env)) != 0 || len(tempEntries(t, env)) != 0 {
		t.Error("an upload over the ceiling left something")
	}
}

// incompressible builds a .tar.gz without compression, so its size is known
// to be over a small ceiling.
func incompressible(t testing.TB, entries []entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&buf, gzip.NoCompression)
	tw := tar.NewWriter(zw)
	for _, e := range entries {
		_ = tw.WriteHeader(&tar.Header{Name: e.name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(e.body))})
		_, _ = tw.Write([]byte(e.body))
	}
	_ = tw.Close()
	_ = zw.Close()
	return buf.Bytes()
}

// More than 20000 files is not a docs site; exactly 20000 is.
func TestTheFileCountCap(t *testing.T) {
	if testing.Short() {
		t.Skip("writes 40000 files")
	}
	env := start(t, nil)
	ci := env.Idp.CIRun(t)
	entries := make([]entry, 0, 20001)
	for i := 0; i < 20001; i++ {
		entries = append(entries, entry{name: fmt.Sprintf("d%d/f%d.txt", i%50, i), body: "x"})
	}
	began := time.Now()
	res, body := send(t, env, "PUT", "/artifacts/docs/docs/site/-/1.0", ci, tarball(t, entries...), nil)
	if res.StatusCode != 400 || body != "the bundle carries more than 20000 files — that is not a docs site" {
		t.Errorf("20001 files: %d %q", res.StatusCode, body)
	}
	res, body = send(t, env, "PUT", "/artifacts/docs/docs/site/-/1.0", ci, tarball(t, entries[:20000]...), nil)
	if res.StatusCode != 201 || !strings.Contains(body, `"fileCount":20000,"totalBytes":20000,`) {
		t.Errorf("20000 files: %d %q", res.StatusCode, body)
	}
	t.Logf("two uploads of 20000 files took %s", time.Since(began))
	if left := tempEntries(t, env); len(left) != 0 {
		t.Errorf("temp entries left: %v", left)
	}
}

// A hostile archive writes nothing outside its version's directory.
func TestAHostileTarball(t *testing.T) {
	env := start(t, func(c *config.Config) { c.Limits.Docs = 1 << 20 })
	ci := env.Idp.CIRun(t)
	outside := filepath.Join(filepath.Dir(env.Data), "outside-the-volume")
	t.Cleanup(func() { os.RemoveAll(outside) })

	// Links and devices are skipped, never made: a later entry "through" a
	// link is a plain file in a plain directory of the site.
	archive := tarball(t,
		entry{name: "escape", typeflag: tar.TypeSymlink, link: outside},
		entry{name: "escape/planted.txt", body: "through the link"},
		entry{name: "up", typeflag: tar.TypeSymlink, link: "../../../.."},
		entry{name: "up/planted.txt", body: "through the other link"},
		entry{name: "hard", typeflag: tar.TypeLink, link: "/etc/passwd"},
		entry{name: "device", typeflag: tar.TypeChar},
		entry{name: "pipe", typeflag: tar.TypeFifo},
		entry{name: ".hidden/.nojekyll", body: ""},
		entry{name: "index.html", body: "fine"},
	)
	res, body := send(t, env, "PUT", "/artifacts/docs/docs/hostile/-/1.0", ci, archive, nil)
	if res.StatusCode != 201 || !strings.Contains(body, `"fileCount":4,`) {
		t.Fatalf("the archive with links: %d %s", res.StatusCode, body)
	}
	if _, err := os.Lstat(outside); !os.IsNotExist(err) {
		t.Errorf("something was written outside the volume: %v", err)
	}
	dir := filepath.Join(env.Data, "docs", "docs", "hostile", "-", "1.0")
	var got []string
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || (!info.Mode().IsRegular() && !info.IsDir()) {
			t.Errorf("%s is a link or a device: %s", path, info.Mode())
		}
		if info.Mode().IsRegular() {
			rel, _ := filepath.Rel(dir, path)
			got = append(got, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{".hidden/.nojekyll", "escape/planted.txt", "index.html", "up/planted.txt"}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("files on the volume: %v, want %v", got, want)
	}
	if res, body := send(t, env, "GET", "/artifacts/docs/docs/hostile/-/1.0/escape/planted.txt", env.Idp.Agent(t), nil, nil); res.StatusCode != 200 || body != "through the link" {
		t.Errorf("the file behind the skipped link: %d %q", res.StatusCode, body)
	}

	// Traversal in every spelling is refused, and the good files before it
	// in the same archive are not kept.
	for _, name := range []string{"../../../outside-the-volume", "a/../../../../outside-the-volume", `..\..\outside-the-volume`, "/tmp/outside-the-volume", "./../outside-the-volume"} {
		archive := tarball(t, entry{name: "index.html", body: "fine"}, entry{name: name, body: "planted"})
		res, body := send(t, env, "PUT", "/artifacts/docs/docs/hostile/-/2.0", ci, archive, nil)
		if res.StatusCode != 400 || !strings.HasPrefix(body, "the bundle carries a") {
			t.Errorf("%q: %d %q", name, res.StatusCode, body)
		}
	}
	// A gzip bomb: 64 MiB of zeros in a few kilobytes stops at the cap.
	var bomb bytes.Buffer
	zw := gzip.NewWriter(&bomb)
	tw := tar.NewWriter(zw)
	_ = tw.WriteHeader(&tar.Header{Name: "zeros.bin", Typeflag: tar.TypeReg, Mode: 0o644, Size: 64 << 20})
	_, _ = io.CopyN(tw, zeros{}, 64<<20)
	_ = tw.Close()
	_ = zw.Close()
	if res, body := send(t, env, "PUT", "/artifacts/docs/docs/hostile/-/2.0", ci, bomb.Bytes(), nil); res.StatusCode != 413 || !strings.Contains(body, "it passed the cap at 'zeros.bin', file 1") {
		t.Errorf("the bomb (%d bytes packed): %d %q", bomb.Len(), res.StatusCode, body)
	}
	if _, err := os.Lstat(outside); !os.IsNotExist(err) {
		t.Errorf("something was written outside the volume: %v", err)
	}
	if _, err := os.Stat(filepath.Join(env.Data, "docs", "docs", "hostile", "-", "2.0")); !os.IsNotExist(err) {
		t.Errorf("a refused version has a directory: %v", err)
	}
	if left := tempEntries(t, env); len(left) != 0 {
		t.Errorf("temp entries left: %v", left)
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

// One file: the headers, HEAD, the media types, and the access time.
func TestServeAFile(t *testing.T) {
	env := start(t, nil)
	agent := env.Idp.Agent(t)
	now := time.Date(2026, 12, 8, 10, 0, 0, 123456789, time.UTC)
	env.Deps.Now = func() time.Time { return now }
	types := map[string]string{
		"index.html": "text/html; charset=utf-8", "a.HTM": "text/html; charset=utf-8", "app.mjs": "text/javascript; charset=utf-8",
		"s.css": "text/css; charset=utf-8", "d.json": "application/json", "d.js.map": "application/json", "n.txt": "text/plain; charset=utf-8",
		"r.md": "text/markdown; charset=utf-8", "i.svg": "image/svg+xml", "i.PNG": "image/png", "i.jpeg": "image/jpeg", "i.webp": "image/webp",
		"f.woff2": "font/woff2", "f.eot": "application/vnd.ms-fontobject", "m.wasm": "application/wasm", "site.webmanifest": "application/manifest+json",
		"openapi.yml": "application/octet-stream", "LICENSE": "application/octet-stream", "v1.2/README": "application/octet-stream",
		"trailing.": "application/octet-stream", ".nojekyll": "application/octet-stream", "x.xml": "application/xml", "v.webm": "video/webm",
	}
	content := map[string]string{}
	for name := range types {
		content[name] = "content of " + name
	}
	publish(t, env, "site", "1.0", site(t, content), nil)
	if v := mustVersions(t, env)["site@1.0"]; v.AccessedAt != nil || !v.PublishedAt.Equal(now.Truncate(time.Microsecond)) {
		t.Errorf("after the publish: accessed %v, published %v", v.AccessedAt, v.PublishedAt)
	}
	for name, want := range types {
		res, body := send(t, env, "GET", "/artifacts/docs/docs/site/-/1.0/"+name, agent, nil, nil)
		if res.StatusCode != 200 || body != content[name] || res.Header.Get("Content-Type") != want {
			t.Errorf("%s: %d %q %q, want %q", name, res.StatusCode, body, res.Header.Get("Content-Type"), want)
		}
	}
	res, body := send(t, env, "GET", "/artifacts/docs/docs/site/-/1.0/index.html", agent, nil, map[string]string{"Range": "bytes=0-3", "If-None-Match": "*"})
	etag := res.Header.Get("ETag")
	if res.StatusCode != 200 || body != "content of index.html" || !regexp.MustCompile(`^"[0-9a-f]{64}"$`).MatchString(etag) ||
		res.Header.Get("Content-Length") != "21" || res.Header.Get("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Errorf("GET with a Range and a condition: %d %q %v", res.StatusCode, body, res.Header)
	}
	for _, absent := range []string{"Last-Modified", "Accept-Ranges", "Content-Disposition", "Content-Security-Policy", "X-Content-Type-Options"} {
		if res.Header.Get(absent) != "" {
			t.Errorf("the header %s is set: %q", absent, res.Header.Get(absent))
		}
	}
	res, body = send(t, env, "HEAD", "/artifacts/docs/docs/site/-/1.0/index.html", agent, nil, nil)
	if res.StatusCode != 200 || body != "" || res.Header.Get("ETag") != etag || res.Header.Get("Content-Length") != "21" || res.Header.Get("Content-Type") != "text/html; charset=utf-8" {
		t.Errorf("HEAD: %d %q %v", res.StatusCode, body, res.Header)
	}
	// The access time moves on a read, at most once an hour, also on HEAD;
	// the version document and the lists do not move it.
	first := now.Truncate(time.Microsecond)
	if v := mustVersions(t, env)["site@1.0"]; v.AccessedAt == nil || !v.AccessedAt.Equal(first) {
		t.Errorf("after the reads: accessed %v, want %v", v.AccessedAt, first)
	}
	now = now.Add(59 * time.Minute)
	send(t, env, "GET", "/artifacts/docs/docs/site/-/1.0/index.html", agent, nil, nil)
	if v := mustVersions(t, env)["site@1.0"]; !v.AccessedAt.Equal(first) {
		t.Errorf("a read within the hour moved the access time to %v", v.AccessedAt)
	}
	now = now.Add(2 * time.Minute)
	send(t, env, "GET", "/artifacts/docs/docs/site/-/1.0", agent, nil, nil)
	send(t, env, "GET", "/artifacts/docs/docs/site", agent, nil, nil)
	send(t, env, "GET", "/artifacts/docs/docs", agent, nil, nil)
	if v := mustVersions(t, env)["site@1.0"]; !v.AccessedAt.Equal(first) {
		t.Errorf("a list moved the access time to %v", v.AccessedAt)
	}
	send(t, env, "HEAD", "/artifacts/docs/docs/site/-/1.0/index.html", agent, nil, nil)
	if v := mustVersions(t, env)["site@1.0"]; !v.AccessedAt.Equal(now.Truncate(time.Microsecond)) {
		t.Errorf("a HEAD after the hour: accessed %v, want %v", v.AccessedAt, now)
	}

	// A browser session reads a file with the cookie alone, and nothing else.
	cookie := func(method, path string) int {
		req, _ := http.NewRequest(method, env.URL+path, nil)
		req.AddCookie(&http.Cookie{Name: "qits-session", Value: testkit.LiveSession})
		res, _ := env.Do(t, req)
		return res.StatusCode
	}
	if got := cookie("GET", "/artifacts/docs/docs/site/-/1.0/index.html"); got != 200 {
		t.Errorf("a file read with a browser session: %d", got)
	}
	if got := cookie("PUT", "/artifacts/docs/docs/site/-/9.0"); got == 201 {
		t.Errorf("a browser session published: %d", got)
	}

	// A row whose file is gone from the volume: the Java service's sentence.
	if err := os.Remove(filepath.Join(env.Data, "docs", "docs", "site", "-", "1.0", "n.txt")); err != nil {
		t.Fatal(err)
	}
	if res, body := send(t, env, "GET", "/artifacts/docs/docs/site/-/1.0/n.txt", agent, nil, nil); res.StatusCode != 404 || body != "the bytes of n.txt in site@1.0 are not stored" {
		t.Errorf("a file that is gone: %d %q", res.StatusCode, body)
	}
}

// The metadata of a publish: how the keys are stored, how the lists show
// and filter them, and the content.hash flow of the CLI's publish-if-changed.
func TestMetadata(t *testing.T) {
	env := start(t, nil)
	agent := env.Idp.Agent(t)
	bundle := site(t, map[string]string{"index.html": "x"})
	now := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	env.Deps.Now = func() time.Time { return now }

	publish(t, env, "site", "1.0", bundle, map[string]string{
		"git.branch.name": "main", "git.commit.hash": strings.Repeat("a", 40), "git.repository.name": "qits-ci-service",
		"content.hash": "sha256:" + strings.Repeat("d", 64), "release.request.qualified-id": "qits-ci-service-rr-1",
		"mediatype": "dropped", "created-at": "dropped", "empty": "",
	})
	now = now.Add(time.Hour)
	// A key in another case arrives the same: Go's server rewrites header
	// names, so the stored key is lower case whatever the client wrote.
	receipt := publish(t, env, "site", "2.0", bundle, map[string]string{"Git.Branch.Name": "feature/x", "CONTENT.HASH": "sha256:" + strings.Repeat("e", 64), "note": `a "quoted" <b> & more`})
	if want := `"metadata":{"content.hash":"sha256:` + strings.Repeat("e", 64) + `","git.branch.name":"feature/x","note":"a \"quoted\" <b> & more"}}`; !strings.HasSuffix(receipt, want) {
		t.Errorf("the receipt's metadata: %s", receipt)
	}

	// The CLI reads versions[0].metadata["content.hash"] of the newest version.
	res, body := send(t, env, "GET", "/artifacts/docs/docs/site", agent, nil, nil)
	var listed struct {
		Name     string
		Versions []struct {
			Version  string
			Metadata map[string]string
		}
	}
	if err := json.Unmarshal([]byte(body), &listed); err != nil || res.StatusCode != 200 || len(listed.Versions) != 2 {
		t.Fatalf("the versions: %d %s", res.StatusCode, body)
	}
	if v := listed.Versions[0]; v.Version != "2.0" || v.Metadata["content.hash"] != "sha256:"+strings.Repeat("e", 64) {
		t.Errorf("the newest version: %+v", v)
	}
	want := map[string]string{
		"content.hash": "sha256:" + strings.Repeat("d", 64), "empty": "", "git.branch.name": "main", "git.commit.hash": strings.Repeat("a", 40),
		"git.repository.name": "qits-ci-service", "release.request.qualified-id": "qits-ci-service-rr-1",
	}
	if got := listed.Versions[1].Metadata; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("the stored metadata: %v, want %v", got, want)
	}
	// The predicates: exact, case-sensitive, ANDed; other parameters are ignored.
	for query, wantVersions := range map[string]string{
		"meta.git.branch.name=main":                                                  "1.0",
		"meta.git.branch.name=feature%2Fx":                                           "2.0",
		"meta.git.branch.name=Main":                                                  "",
		"meta.git.branch.name=main&meta.git.repository.name=nope":                    "",
		"meta.git.branch.name=main&meta.git.repository.name=qits-ci-service&other=1": "1.0",
		"meta.empty=":  "1.0",
		"meta.absent=": "",
		"meta.git.branch.name=x&meta.git.branch.name=main": "1.0", // the last value counts
		"branch=main": "2.0,1.0",
	} {
		res, body := send(t, env, "GET", "/artifacts/docs/docs/site?"+query, agent, nil, nil)
		listed.Versions = nil
		_ = json.Unmarshal([]byte(body), &listed)
		var got []string
		for _, v := range listed.Versions {
			got = append(got, v.Version)
		}
		if res.StatusCode != 200 || strings.Join(got, ",") != wantVersions || (wantVersions == "" && !strings.HasSuffix(body, `"versions":[]}`)) {
			t.Errorf("?%s: %d %s, want versions %q", query, res.StatusCode, body, wantVersions)
		}
	}
	// The catalog names the newest version's repository, or leaves the key out.
	if res, body := send(t, env, "GET", "/artifacts/docs/docs", agent, nil, nil); res.StatusCode != 200 ||
		body != `{"sites":[{"name":"site","versionCount":2,"latestVersion":"2.0","latestPublishedAt":"2026-03-01T01:00:00Z"}]}` {
		t.Errorf("the catalog: %d %s", res.StatusCode, body)
	}
}

// Two publishers of one version at the same moment, on two views of the
// volume as two processes have them: one wins whole, the others get 409.
func TestTwoWritersOfOneVersion(t *testing.T) {
	env := start(t, nil)
	ci := env.Idp.CIRun(t)
	// The second process: its own view of the volume, the same database.
	volume, err := blobfs.Open(env.Data)
	if err != nil {
		t.Fatal(err)
	}
	other := *env.Deps
	other.Volume, other.Files = volume, &files.Files{Volume: volume, DB: env.Pool}
	other.Guard = &ingress.PublishGuard{}
	second := http.NewServeMux()
	docs.Register(second, &other)

	for round := 0; round < 5; round++ {
		version := fmt.Sprintf("1.%d", round)
		const writers = 8
		var wg sync.WaitGroup
		statuses := make([]int, writers)
		bodies := make([]string, writers)
		for i := 0; i < writers; i++ {
			// Every writer brings other files, so a mix would show.
			content := map[string]string{"index.html": fmt.Sprint("writer ", i)}
			for f := 0; f < 20; f++ {
				content[fmt.Sprintf("w%d/f%d.txt", i, f)] = fmt.Sprint("writer ", i)
			}
			bundle := site(t, content)
			wg.Add(1)
			go func() {
				defer wg.Done()
				if i%2 == 0 {
					res, body := send(t, env, "PUT", "/artifacts/docs/docs/raced/-/"+version, ci, bundle, nil)
					statuses[i], bodies[i] = res.StatusCode, body
					return
				}
				req, _ := http.NewRequest("PUT", "/artifacts/docs/docs/raced/-/"+version, bytes.NewReader(bundle))
				rec := newRecorder()
				second.ServeHTTP(rec, req)
				statuses[i], bodies[i] = rec.status, rec.body.String()
			}()
		}
		wg.Wait()
		winner := -1
		for i, status := range statuses {
			switch {
			case status == 201 && winner < 0:
				winner = i
			case status == 409 && strings.HasPrefix(bodies[i], "version "+version+" of raced is already published (21 files)"):
			default:
				t.Errorf("round %d, writer %d: %d %s", round, i, status, bodies[i])
			}
		}
		if winner < 0 {
			t.Fatalf("round %d: nobody won: %v", round, statuses)
		}
		list, err := docs.Files(context.Background(), env.Pool, "docs", "raced", version)
		if err != nil || len(list) != 21 {
			t.Fatalf("round %d: %d file rows, %v", round, len(list), err)
		}
		for _, f := range list {
			if f.Path != "index.html" && !strings.HasPrefix(f.Path, fmt.Sprintf("w%d/", winner)) {
				t.Errorf("round %d: the file row %s is not the winner's (writer %d)", round, f.Path, winner)
			}
			raw, err := os.ReadFile(filepath.Join(env.Data, "docs", "docs", "raced", "-", version, f.Path))
			if err != nil || string(raw) != fmt.Sprint("writer ", winner) {
				t.Errorf("round %d: %s holds %q, %v", round, f.Path, raw, err)
			}
		}
		onDisk := 0
		_ = filepath.Walk(filepath.Join(env.Data, "docs", "docs", "raced", "-", version), func(_ string, info os.FileInfo, _ error) error {
			if info != nil && info.Mode().IsRegular() {
				onDisk++
			}
			return nil
		})
		if onDisk != 21 {
			t.Errorf("round %d: %d files on the volume, want the winner's 21", round, onDisk)
		}
	}
	if left := tempEntries(t, env); len(left) != 0 {
		t.Errorf("temp entries left: %v", left)
	}
}

// recorder is a minimal ResponseWriter for a handler called without a server.
type recorder struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func newRecorder() *recorder { return &recorder{header: http.Header{}, status: 200} }

func (r *recorder) Header() http.Header         { return r.header }
func (r *recorder) WriteHeader(status int)      { r.status = status }
func (r *recorder) Write(p []byte) (int, error) { return r.body.Write(p) }

// The Go API the GC and the explorer use.
func TestTheGoAPI(t *testing.T) {
	env := start(t, nil)
	ctx := context.Background()
	now := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	env.Deps.Now = func() time.Time { return now }
	// The same bytes at two paths count once in the distinct bytes.
	publish(t, env, "@qits/ui", "2026.501.1", site(t, map[string]string{"a.txt": "same", "b.txt": "same", "c.txt": "other"}), map[string]string{"git.repository.name": "qits-ui-jslib"})
	now = now.Add(time.Hour)
	publish(t, env, "@qits/ui", "2026.501.2", site(t, map[string]string{"a.txt": "same"}), nil)
	publish(t, env, "@changelog/qits-ui-jslib", "2026.501.2", site(t, map[string]string{"CHANGELOG.md": "# Changelog\n"}), nil)

	versions, err := docs.Versions(ctx, env.Pool, "docs")
	if err != nil || len(versions) != 3 {
		t.Fatalf("Versions: %v %v", versions, err)
	}
	if v := versions[1]; v.Name != "@qits/ui" || v.Version != "2026.501.2" || versions[2].Version != "2026.501.1" || versions[0].Name != "@changelog/qits-ui-jslib" {
		t.Errorf("the order of Versions: %v", versions)
	}
	if v := versions[2]; v.FileCount != 3 || v.TotalBytes != 13 || v.StoredFiles != 3 || v.StoredBytes != 9 || v.Source != files.SourcePublish ||
		v.StoredAt.IsZero() || v.AccessedAt != nil || v.Meta["git.repository.name"] != "qits-ui-jslib" || v.PublishedBy != "ci-run-1" {
		t.Errorf("a version: %+v", v)
	}
	catalog := docs.Catalog(versions)
	if len(catalog) != 2 || catalog[1].Name != "@qits/ui" || catalog[1].VersionCount != 2 || catalog[1].LatestVersion != "2026.501.2" || catalog[1].LatestRepository != nil {
		t.Errorf("Catalog: %+v", catalog)
	}
	list, err := docs.Files(ctx, env.Pool, "docs", "@qits/ui", "2026.501.1")
	if err != nil || len(list) != 3 || list[0].Path != "a.txt" || !list[0].Stored || list[0].Size != 4 || list[0].SHA256 != list[1].SHA256 || list[0].MediaType != "text/plain; charset=utf-8" {
		t.Errorf("Files: %+v %v", list, err)
	}
	// The repository list shows versions as items and the distinct bytes.
	res, body := env.Request(t, "GET", "/artifacts/api/repositories", env.Idp.Agent(t), "")
	if res.StatusCode != 200 || !regexp.MustCompile(`\{"name":"docs","type":"docs","createdAt":"[^"]+","itemCount":3,"sizeBytes":21\}`).MatchString(body) {
		t.Errorf("the repository list: %d %s", res.StatusCode, body)
	}

	// Delete removes the rows and the directory together; the other version stays.
	dir := filepath.Join(env.Data, "docs", "docs", "@qits", "ui", "-")
	if gone, err := docs.Delete(ctx, env.Deps, "docs", "@qits/ui", "2026.501.1"); err != nil || !gone {
		t.Fatalf("Delete: %v %v", gone, err)
	}
	if gone, err := docs.Delete(ctx, env.Deps, "docs", "@qits/ui", "2026.501.1"); err != nil || gone {
		t.Errorf("Delete again: %v %v", gone, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "2026.501.1")); !os.IsNotExist(err) {
		t.Errorf("the deleted version's directory: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "2026.501.2", "a.txt")); err != nil {
		t.Errorf("the other version's file: %v", err)
	}
	var rows int
	if err := env.Pool.QueryRow(ctx, `SELECT count(*) FROM stored_file WHERE path LIKE 'docs/docs/@qits/ui/-/2026.501.1/%'`).Scan(&rows); err != nil || rows != 0 {
		t.Errorf("stored_file rows of the deleted version: %d %v", rows, err)
	}
	if err := env.Pool.QueryRow(ctx, `SELECT count(*) FROM stored_file WHERE repository = 'docs'`).Scan(&rows); err != nil || rows != 2 {
		t.Errorf("stored_file rows left: %d %v", rows, err)
	}
	agent := env.Idp.Agent(t)
	if res, _ := send(t, env, "GET", "/artifacts/docs/docs/@qits/ui/-/2026.501.1/a.txt", agent, nil, nil); res.StatusCode != 404 {
		t.Errorf("a file of the deleted version: %d", res.StatusCode)
	}
	// No tombstone: the version may be published again.
	publish(t, env, "@qits/ui", "2026.501.1", site(t, map[string]string{"new.txt": "again"}), nil)
	if res, body := send(t, env, "GET", "/artifacts/docs/docs/@qits/ui/-/2026.501.1/new.txt", agent, nil, nil); res.StatusCode != 200 || body != "again" {
		t.Errorf("the version published again: %d %q", res.StatusCode, body)
	}
}

var _ = app.RoleAdmin

// A version copied from the retired Java service may list a file whose
// bytes never arrived: the version answers, the file is a 404.
func TestCopiedVersionWithoutBytes(t *testing.T) {
	env := start(t, nil)
	agent := env.Idp.Agent(t)
	ctx := t.Context()
	if _, err := env.Pool.Exec(ctx, `INSERT INTO docs_site (repository, name, version, file_count, total_bytes, published_at, source, stored_at)
		VALUES ('docs', 'old', '1.0', 1, 5, now(), 'upstream', now())`); err != nil {
		t.Fatal(err)
	}
	if _, err := env.Pool.Exec(ctx, `INSERT INTO docs_file (repository, name, version, path, media_type)
		VALUES ('docs', 'old', '1.0', 'index.html', 'text/html; charset=utf-8')`); err != nil {
		t.Fatal(err)
	}
	if res, body := send(t, env, "GET", "/artifacts/docs/docs/old/-/1.0", agent, nil, nil); res.StatusCode != 200 || !strings.Contains(body, `"index.html"`) {
		t.Errorf("the version: %d %s", res.StatusCode, body)
	}
	res, body := send(t, env, "GET", "/artifacts/docs/docs/old/-/1.0/index.html", agent, nil, nil)
	if res.StatusCode != 404 || body != "the bytes of index.html in old@1.0 are not stored" {
		t.Errorf("the file: %d %q", res.StatusCode, body)
	}
}
