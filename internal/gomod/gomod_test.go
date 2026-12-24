package gomod

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/config"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/contenthash"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// prefix is the platform module prefix of a test service.
const prefix = "qits." + testkit.Domain

// fixture is a running service with the tokens a test needs.
type fixture struct {
	t         *testing.T
	env       *testkit.Env
	ci, agent string
}

func start(t *testing.T, opts testkit.Options) *fixture {
	t.Helper()
	opts.Families = []app.Family{repositories.Family(), Family()}
	env := testkit.Start(t, opts)
	return &fixture{t, env, env.Idp.CIRun(t), env.Idp.Agent(t)}
}

// send sends one request. headers are name, value pairs.
func (f *fixture) send(method, url, bearer string, body []byte, headers ...string) (*http.Response, string) {
	f.t.Helper()
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, url, r)
	if err != nil {
		f.t.Fatal(err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	return f.env.Do(f.t, req)
}

func (f *fixture) get(path string) (*http.Response, string) {
	f.t.Helper()
	return f.send("GET", f.env.URL+Mount+path, f.agent, nil)
}

func (f *fixture) put(path string, body []byte, headers ...string) (*http.Response, string) {
	f.t.Helper()
	return f.send("PUT", f.env.URL+Mount+path, f.ci, body, headers...)
}

// at is the path of a version's files below the mount, without the suffix.
func at(module, version string) string {
	return "/go/" + Escape(module) + "/@v/" + Escape(version)
}

func goMod(module string, requires ...string) []byte {
	text := "module " + module + "\n\ngo 1.24\n"
	for _, r := range requires {
		text += "\nrequire " + r + "\n"
	}
	return []byte(text)
}

// zipOf builds a module zip: name and content pairs below <module>@<version>/.
func zipOf(module, version string, entries ...string) []byte {
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	for i := 0; i+1 < len(entries); i += 2 {
		w, err := z.Create(module + "@" + version + "/" + entries[i])
		if err != nil {
			panic(err)
		}
		_, _ = w.Write([]byte(entries[i+1]))
	}
	if err := z.Close(); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

// moduleZip is a valid zip of the module with its go.mod and one source file.
func moduleZip(module, version string, requires ...string) []byte {
	return zipOf(module, version, "go.mod", string(goMod(module, requires...)), "hello.go", "package hello\n\nconst Version = \""+version+"\"\n")
}

// publishVersion publishes the .mod and the .zip of a version.
func (f *fixture) publishVersion(module, version string, requires ...string) (mod, zipped []byte) {
	f.t.Helper()
	mod, zipped = goMod(module, requires...), moduleZip(module, version, requires...)
	if res, body := f.put(at(module, version)+".mod", mod); res.StatusCode != 201 {
		f.t.Fatalf("publish %s@%s .mod: %d %s", module, version, res.StatusCode, body)
	}
	if res, body := f.put(at(module, version)+".zip", zipped); res.StatusCode != 201 {
		f.t.Fatalf("publish %s@%s .zip: %d %s", module, version, res.StatusCode, body)
	}
	return mod, zipped
}

func sha(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// wantError checks an error of this family: status, exact body, plain text, no newline.
func wantError(t *testing.T, what string, res *http.Response, body string, status int, message string) {
	t.Helper()
	if res.StatusCode != status || body != message {
		t.Errorf("%s: %d %q, want %d %q", what, res.StatusCode, body, status, message)
	}
	if ct := res.Header.Get("Content-Type"); ct != "text/plain; charset=utf-8" {
		t.Errorf("%s: Content-Type %q", what, ct)
	}
}

const noRepo = `no such go repository 'nope'; create it with PUT /artifacts/api/repositories/nope {"type":"go-modules"} (or "go-proxy")`

func TestRouteTable(t *testing.T) {
	f := start(t, testkit.Options{})
	m := prefix + "/x"
	f.publishVersion(m, "v1.0.0")
	for _, c := range []struct {
		method, path string
		status       int
		body         string
	}{
		{"DELETE", at(m, "v1.0.0") + ".zip", 405, "this go repository does not implement delete"},
		{"DELETE", "/go/anything", 405, "this go repository does not implement delete"},
		{"DELETE", "/UPPER/x/@v/list", 405, "this go repository does not implement delete"},
		{"DELETE", "", 405, "this go repository does not implement delete"},
		{"GET", "", 404, "not a route this go repository serves: /artifacts/go"},
		{"GET", "/go", 404, "not a route this go repository serves: /artifacts/go/go"},
		{"GET", "/go/", 404, "not a route this go repository serves: /artifacts/go/go/"},
		{"GET", "/Go/x/@v/list", 404, "not a route this go repository serves: /artifacts/go/Go/x/@v/list"},
		{"GET", "/.go/x/@v/list", 404, "not a route this go repository serves: /artifacts/go/.go/x/@v/list"},
		{"GET", "/" + strings.Repeat("a", 65) + "/x/@v/list", 404, "not a route this go repository serves: /artifacts/go/" + strings.Repeat("a", 65) + "/x/@v/list"},
		{"POST", at(m, "v1.0.0") + ".zip", 404, "not a route this go repository serves: /artifacts/go" + at(m, "v1.0.0") + ".zip"},
		{"PATCH", "/go/x", 404, "not a route this go repository serves: /artifacts/go/go/x"},
		{"GET", "/nope/" + m + "/@v/list", 404, noRepo},
		{"GET", "/maven/" + m + "/@v/list", 404, strings.ReplaceAll(noRepo, "nope", "maven")}, // another type
		{"GET", "/go/" + m, 404, "not a GOPROXY path: " + m},
		{"GET", "/go/" + m + "/@v/", 404, "not a GOPROXY path: " + m + "/@v/"},
		{"GET", "/go/" + m + "/@v/v1.0.0.tar", 404, "not a GOPROXY path: " + m + "/@v/v1.0.0.tar"},
		{"GET", "/go/sumdb/sum.golang.org/supported", 404, "this repository does not proxy a checksum database"},
		{"GET", "/go/sumdb/sum.golang.org/lookup/" + m + "@v1.0.0", 404, "this repository does not proxy a checksum database"},
		{"GET", "/go/" + prefix + "/X/@v/list", 404, "invalid module path " + prefix + "/X: invalid escaping"},
		{"GET", "/go/nodot/x/@v/list", 404, "invalid module path nodot/x: the first path element 'nodot' has no dot; it must be a host name"},
		{"GET", "/go/" + prefix + "/a%20b/@latest", 404, "invalid module path " + prefix + "/a b: invalid character ' ' in element 'a b'"},
		{"GET", "/go/" + m + "/@v/master.info", 404, "invalid version master: not a canonical semantic version"},
		{"GET", "/go/" + m + "/@v/v1.0.info", 404, "invalid version v1.0: not a canonical semantic version"},
		{"GET", "/go/" + m + "/@v/v1.0.0-RC1.mod", 404, "invalid version v1.0.0-RC1: not a canonical semantic version"},
		{"GET", "/go/" + m + "/@v/v0.20261204.081632.zip", 404, "invalid version v0.20261204.081632: not a canonical semantic version"},
		{"GET", at(m, "v1.0.1") + ".info", 404, "not found: " + m + "@v1.0.1"},
		{"GET", at(m, "v1.0.1") + ".mod", 404, "not found: " + m + "@v1.0.1"},
		{"HEAD", at(m, "v1.0.1") + ".zip", 404, ""},
		{"GET", "/go/" + prefix + "/none/@v/list", 404, "not found: no published versions of " + prefix + "/none"},
		{"GET", "/go/" + prefix + "/none/@latest", 404, "not found: no published versions of " + prefix + "/none"},
		// A hosted read does not ask for the platform prefix.
		{"GET", "/go/example.com/other/@v/list", 404, "not found: no published versions of example.com/other"},
	} {
		res, body := f.send(c.method, f.env.URL+Mount+c.path, f.agent, nil)
		wantError(t, c.method+" "+c.path, res, body, c.status, c.body)
		if res.Header.Get("Allow") != "" {
			t.Errorf("%s %s: an Allow header", c.method, c.path)
		}
	}
	// Without a credential the gate answers, not this family.
	if res, _ := f.send("GET", f.env.URL+Mount+at(m, "v1.0.0")+".mod", "", nil); res.StatusCode != 401 {
		t.Errorf("a read without a credential: %d", res.StatusCode)
	}
}

func TestPublishAndRead(t *testing.T) {
	f := start(t, testkit.Options{})
	m, v := prefix+"/Team/lib", "v0.20261204.81632"
	mod, zipped := goMod(m), moduleZip(m, v)
	before := time.Now().UTC().Truncate(time.Second)

	// The .mod alone: 201, and the version stays invisible on every route.
	res, body := f.put(at(m, v)+".mod", mod)
	if res.StatusCode != 201 || body != "stored\n" || res.Header.Get("Content-Type") != "text/plain; charset=utf-8" ||
		res.Header.Get("Content-Length") != "7" || res.Header.Get("Cache-Control") != "" || res.Header.Get("Location") != "" {
		t.Fatalf("publish .mod: %d %q %v", res.StatusCode, body, res.Header)
	}
	for _, path := range []string{at(m, v) + ".mod", at(m, v) + ".info", at(m, v) + ".zip"} {
		res, body := f.get(path)
		wantError(t, "before the zip: "+path, res, body, 404, "not found: "+m+"@"+v)
	}
	for _, path := range []string{"/go/" + Escape(m) + "/@v/list", "/go/" + Escape(m) + "/@latest"} {
		res, body := f.get(path)
		wantError(t, "before the zip: "+path, res, body, 404, "not found: no published versions of "+m)
	}
	// The unescaped path is not the module.
	if res, body := f.get("/go/" + m + "/@v/list"); res.StatusCode != 404 || !strings.Contains(body, "invalid escaping") {
		t.Errorf("an unescaped upper-case path: %d %q", res.StatusCode, body)
	}

	if res, body := f.put(at(m, v)+".zip", zipped); res.StatusCode != 201 || body != "stored\n" {
		t.Fatalf("publish .zip: %d %q", res.StatusCode, body)
	}
	after := time.Now().UTC()

	// The files, with the exact headers.
	for kind, want := range map[string]struct {
		body        []byte
		contentType string
	}{
		"mod": {mod, "text/plain; charset=utf-8"},
		"zip": {zipped, "application/zip"},
	} {
		for _, method := range []string{"GET", "HEAD"} {
			res, body := f.send(method, f.env.URL+Mount+at(m, v)+"."+kind, f.agent, nil)
			if res.StatusCode != 200 || res.Header.Get("Content-Type") != want.contentType ||
				res.Header.Get("Content-Length") != itoa(len(want.body)) || res.Header.Get("ETag") != `"`+sha(want.body)+`"` ||
				res.Header.Get("Cache-Control") != "public, max-age=31536000, immutable" ||
				res.Header.Get("Last-Modified") != "" || res.Header.Get("Accept-Ranges") != "" {
				t.Errorf("%s .%s: %d %v", method, kind, res.StatusCode, res.Header)
			}
			if method == "GET" && body != string(want.body) || method == "HEAD" && body != "" {
				t.Errorf("%s .%s: wrong body (%d bytes)", method, kind, len(body))
			}
		}
	}
	// Range and If-None-Match are not read: always the whole file.
	if res, body := f.send("GET", f.env.URL+Mount+at(m, v)+".mod", f.agent, nil, "Range", "bytes=0-3", "If-None-Match", `"`+sha(mod)+`"`); res.StatusCode != 200 || body != string(mod) {
		t.Errorf("Range and If-None-Match: %d %q", res.StatusCode, body)
	}

	// The derived .info: exact bytes, the time the zip landed, whole seconds.
	res, info := f.get(at(m, v) + ".info")
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != "application/json" || res.Header.Get("ETag") != "" ||
		res.Header.Get("Cache-Control") != "public, max-age=31536000, immutable" || res.Header.Get("Content-Length") != itoa(len(info)) {
		t.Errorf("derived .info: %d %v", res.StatusCode, res.Header)
	}
	const head, tail = `{"Version":"v0.20261204.81632","Time":"`, "\"}\n"
	if !strings.HasPrefix(info, head) || !strings.HasSuffix(info, tail) {
		t.Fatalf("derived .info: %q", info)
	}
	stamp, err := time.Parse("2006-01-02T15:04:05Z", info[len(head):len(info)-len(tail)])
	if err != nil || stamp.Before(before) || stamp.After(after) {
		t.Errorf("derived .info time %q: %v (publish between %s and %s)", info, err, before, after)
	}
	if _, again := f.get(at(m, v) + ".info"); again != info {
		t.Errorf("the derived .info moved: %q then %q", info, again)
	}

	// @v/list and @latest.
	res, body = f.get("/go/" + Escape(m) + "/@v/list")
	if res.StatusCode != 200 || body != v+"\n" || res.Header.Get("Content-Type") != "text/plain; charset=utf-8" ||
		res.Header.Get("Cache-Control") != "no-cache" || res.Header.Get("ETag") != "" || res.Header.Get("Content-Length") != itoa(len(v)+1) {
		t.Errorf("list: %d %q %v", res.StatusCode, body, res.Header)
	}
	res, body = f.get("/go/" + Escape(m) + "/@latest")
	if res.StatusCode != 200 || body != info || res.Header.Get("Content-Type") != "application/json" || res.Header.Get("Cache-Control") != "no-cache" || res.Header.Get("ETag") != "" {
		t.Errorf("latest: %d %q %v", res.StatusCode, body, res.Header)
	}
	if res, body := f.send("HEAD", f.env.URL+Mount+"/go/"+Escape(m)+"/@v/list", f.agent, nil); res.StatusCode != 200 || body != "" || res.Header.Get("Content-Length") != itoa(len(v)+1) {
		t.Errorf("HEAD list: %d %q %v", res.StatusCode, body, res.Header)
	}

	// On the volume: the GOPROXY layout, with the escaped names.
	for kind, want := range map[string][]byte{"mod": mod, "zip": zipped} {
		raw, err := os.ReadFile(filepath.Join(f.env.Data, "go", "go", prefix, "!team", "lib", "@v", v+"."+kind))
		if err != nil || !bytes.Equal(raw, want) {
			t.Errorf("the .%s on the volume: %v", kind, err)
		}
	}
	// In Postgres: metadata only, with the real-case names and the publisher.
	versions, err := ListVersions(t.Context(), f.env.Pool, "go")
	if err != nil || len(versions) != 1 || versions[0].Module != m || versions[0].Version != v || len(versions[0].Files) != 2 || !versions[0].Published() {
		t.Fatalf("rows: %+v %v", versions, err)
	}
	row, err := f.env.Deps.Files.Get(t.Context(), versions[0].Files[0].Path)
	if err != nil || row.PublishedBy == nil || *row.PublishedBy != "ci-run-1" || row.Source != "publish" || row.AccessedAt.Valid == false {
		t.Errorf("stored_file row: %+v %v", row, err)
	}

	// A published .info is served as it was sent, and @latest serves it too.
	own := []byte(`{"Version":"` + v + `","Time":"2026-12-04T08:16:32Z","Origin":{"VCS":"git"}}`)
	if res, body := f.put(at(m, v)+".info", own); res.StatusCode != 201 {
		t.Fatalf("publish .info: %d %q", res.StatusCode, body)
	}
	res, body = f.get(at(m, v) + ".info")
	if res.StatusCode != 200 || body != string(own) || res.Header.Get("ETag") != `"`+sha(own)+`"` || res.Header.Get("Content-Type") != "application/json" {
		t.Errorf("stored .info: %d %q %v", res.StatusCode, body, res.Header)
	}
	if _, body := f.get("/go/" + Escape(m) + "/@latest"); body != string(own) {
		t.Errorf("latest with a stored .info: %q", body)
	}
}

func TestPublishOrderDoesNotMatter(t *testing.T) {
	f := start(t, testkit.Options{})
	m, v := prefix+"/order", "v1.0.0"
	info := []byte(`{"Version":"v1.0.0"}`)
	for _, step := range []struct {
		kind string
		body []byte
	}{{"info", info}, {"zip", moduleZip(m, v)}} {
		if res, body := f.put(at(m, v)+"."+step.kind, step.body); res.StatusCode != 201 {
			t.Fatalf("publish .%s: %d %q", step.kind, res.StatusCode, body)
		}
		// An .info alone, or with the zip: still invisible.
		if res, _ := f.get(at(m, v) + ".info"); res.StatusCode != 404 {
			t.Errorf("after the .%s: the .info answers %d", step.kind, res.StatusCode)
		}
	}
	if res, body := f.put(at(m, v)+".mod", goMod(m)); res.StatusCode != 201 {
		t.Fatalf("publish .mod: %d %q", res.StatusCode, body)
	}
	if res, body := f.get(at(m, v) + ".info"); res.StatusCode != 200 || body != string(info) {
		t.Errorf("the .info: %d %q", res.StatusCode, body)
	}
}

func TestListAndLatestChoice(t *testing.T) {
	f := start(t, testkit.Options{})
	m := prefix + "/many"
	const pseudo = "v0.0.0-20260101120000-abcdefabcdef"
	list := func() string { _, body := f.get("/go/" + m + "/@v/list"); return body }
	latest := func() string {
		res, body := f.get("/go/" + m + "/@latest")
		if res.StatusCode != 200 {
			t.Fatalf("latest: %d %s", res.StatusCode, body)
		}
		return body[len(`{"Version":"`):strings.Index(body, `","Time"`)]
	}
	// Only a pseudo-version: an empty list with 200, and it is the latest.
	f.publishVersion(m, pseudo)
	if res, body := f.get("/go/" + m + "/@v/list"); res.StatusCode != 200 || body != "" {
		t.Errorf("only a pseudo-version: %d %q", res.StatusCode, body)
	}
	if got := latest(); got != pseudo {
		t.Errorf("latest of only a pseudo-version: %s", got)
	}
	// A pre-release beats the pseudo-version; a release beats a higher pre-release.
	f.publishVersion(m, "v0.20261205.1-rc.1")
	if got := latest(); got != "v0.20261205.1-rc.1" {
		t.Errorf("latest with a pre-release: %s", got)
	}
	f.publishVersion(m, "v0.20261204.81632")
	f.publishVersion(m, "v0.20261128.112701")
	if got := latest(); got != "v0.20261204.81632" {
		t.Errorf("latest with releases: %s", got)
	}
	// A .mod alone is not in the list.
	if res, _ := f.put(at(m, "v0.20270101.1")+".mod", goMod(m)); res.StatusCode != 201 {
		t.Fatal("publish a .mod alone")
	}
	if got, want := list(), "v0.20261128.112701\nv0.20261204.81632\nv0.20261205.1-rc.1\n"; got != want {
		t.Errorf("list: %q, want %q", got, want)
	}
}

func TestPublishRefusals(t *testing.T) {
	f := start(t, testkit.Options{Config: func(c *config.Config) { c.Limits.GoZip = 4096 }})
	m, v := prefix+"/lib", "v1.0.0"
	base := at(m, v)
	const hash = "v1:sha256:" + "ab12"
	big := func(n int) []byte { return bytes.Repeat([]byte("x"), n) }
	for _, c := range []struct {
		what, path string
		body       []byte
		headers    []string
		status     int
		message    string
	}{
		{"an unknown repository", "/nope/" + m + "/@v/v1.0.0.mod", goMod(m), nil, 404, noRepo},
		{"a list", "/go/" + m + "/@v/list", nil, nil, 405, "only <module>/@v/<version>.mod, .zip and .info can be published"},
		{"a latest", "/go/" + m + "/@latest", nil, nil, 405, "only <module>/@v/<version>.mod, .zip and .info can be published"},
		{"a sumdb path", "/go/sumdb/sum.golang.org/latest", nil, nil, 405, "only <module>/@v/<version>.mod, .zip and .info can be published"},
		{"no GOPROXY path", "/go/" + m + "/x.tar", nil, nil, 405, "only <module>/@v/<version>.mod, .zip and .info can be published"},
		{"a bad escape", "/go/" + prefix + "/Lib/@v/v1.0.0.mod", goMod(m), nil, 400, "invalid module path " + prefix + "/Lib: invalid escaping"},
		{"a bad module path", "/go/" + prefix + "/.lib/@v/v1.0.0.mod", goMod(m), nil, 400, "invalid module path " + prefix + "/.lib: leading or trailing dot in element '.lib'"},
		{"a module outside the prefix", "/go/example.com/lib/@v/v1.0.0.mod", goMod("example.com/lib"), nil, 403, "example.com/lib is not under the platform's module prefix " + prefix},
		{"a look-alike prefix", "/go/" + prefix + ".evil/lib/@v/v1.0.0.mod", nil, nil, 403, prefix + ".evil/lib is not under the platform's module prefix " + prefix},
		{"a branch name", "/go/" + m + "/@v/master.mod", goMod(m), nil, 400, "invalid version master: not a canonical semantic version (vMAJOR.MINOR.PATCH, no leading zeros)"},
		{"a zero-padded version", "/go/" + m + "/@v/v0.20261204.081632.mod", goMod(m), nil, 400, "invalid version v0.20261204.081632: not a canonical semantic version (vMAJOR.MINOR.PATCH, no leading zeros)"},
		{"an unescaped version", "/go/" + m + "/@v/v1.0.0-RC1.mod", goMod(m), nil, 400, "invalid version v1.0.0-RC1: not a canonical semantic version (vMAJOR.MINOR.PATCH, no leading zeros)"},
		{"a major version without its suffix", "/go/" + m + "/@v/v2.0.0.mod", goMod(m), nil, 400, "version v2.0.0 has major version 2 but the module path has no /v2 suffix"},
		{"a suffix with another major", "/go/" + m + "/v2/@v/v3.0.0.mod", goMod(m + "/v2"), nil, 400, "version v3.0.0 does not match the module path's /v2 suffix"},
		{"a bad content hash on a .mod", base + ".mod", goMod(m), []string{contenthash.Header, "sha256:abc"}, 400, "X-Artifacts-Content-Hash 'sha256:abc' is not v<n>:<alg>:<hex>"},
		{"a bad content hash on a .zip", base + ".zip", moduleZip(m, v), []string{contenthash.Header, "v1:SHA256:AB"}, 400, "X-Artifacts-Content-Hash 'v1:SHA256:AB' is not v<n>:<alg>:<hex>"},
		{"a .mod of another module", base + ".mod", goMod(prefix + "/other"), nil, 400, "the .mod declares module " + prefix + "/other, not " + m},
		{"a .mod without a module line", base + ".mod", []byte("go 1.24\n"), nil, 400, "the .mod declares module null, not " + m},
		{"an empty .mod", base + ".mod", nil, nil, 400, "the .mod declares module null, not " + m},
		{"an empty .info", base + ".info", nil, nil, 400, `the .info must be a JSON object with "Version": "v1.0.0"`},
		{"an .info of another version", base + ".info", []byte(`{"Version":"v1.0.1"}`), nil, 400, `the .info must be a JSON object with "Version": "v1.0.0"`},
		{"an .info that is an array", base + ".info", []byte(`["v1.0.0"]`), nil, 400, `the .info must be a JSON object with "Version": "v1.0.0"`},
		{"an .info with a bad time", base + ".info", []byte(`{"Version":"v1.0.0","Time":"yesterday"}`), nil, 400, "the .info's Time is not an RFC 3339 time: yesterday"},
		{"an .info with a time without offset", base + ".info", []byte(`{"Version":"v1.0.0","Time":"2026-01-01T00:00:00"}`), nil, 400, "the .info's Time is not an RFC 3339 time: 2026-01-01T00:00:00"},
		{"an .info with a null time", base + ".info", []byte(`{"Version":"v1.0.0","Time":null}`), nil, 400, "the .info's Time is not an RFC 3339 time: null"},
		{"a .mod over its cap", base + ".mod", big(MaxModBytes + 1), nil, 413, "Upload exceeds the repository type's size cap of 16777216 bytes"},
		{"an .info over its cap", base + ".info", big(MaxInfoBytes + 1), nil, 413, "Upload exceeds the repository type's size cap of 65536 bytes"},
		{"a .zip over the configured cap", base + ".zip", big(4097), nil, 413, "Upload exceeds the repository type's size cap of 4096 bytes"},
	} {
		res, body := f.put(c.path, c.body, c.headers...)
		wantError(t, c.what, res, body, c.status, c.message)
	}
	// JSON that does not parse: the status and the start of the sentence (the parser's words differ).
	if res, body := f.put(base+".info", []byte(`{"Version":`)); res.StatusCode != 400 || !strings.HasPrefix(body, "the .info is not JSON: ") {
		t.Errorf("a broken .info: %d %q", res.StatusCode, body)
	}

	// Zips the go command would refuse: 400, with the fixed start.
	other := "v1.0.1"
	for what, body := range map[string][]byte{
		"not a zip":                  []byte("not a zip at all"),
		"no files":                   zipOf(m, v),
		"a file outside the prefix":  zipOf(m, other, "go.mod", string(goMod(m))),
		"a go.mod below the root":    zipOf(m, v, "go.mod", string(goMod(m)), "sub/go.mod", "module x\n"),
		"a go.mod in the wrong case": zipOf(m, v, "GO.MOD", string(goMod(m))),
		"names that collide by case": zipOf(m, v, "a.go", "package a\n", "A.go", "package a\n"),
		"a path that is not clean":   zipOf(m, v, "a/../b.go", "package b\n"),
		"a reserved Windows name":    zipOf(m, v, "con.go", "package b\n"),
	} {
		res, text := f.put(base+".zip", body)
		if res.StatusCode != 400 || !strings.HasPrefix(text, "invalid module zip: ") || res.Header.Get("Content-Type") != "text/plain; charset=utf-8" {
			t.Errorf("a zip with %s: %d %q", what, res.StatusCode, text)
		}
	}
	// A zip whose bytes do not match its own sizes and CRC.
	broken := zipOf(m, v, "a.txt", strings.Repeat("hello ", 40))
	broken[len(m+"@"+v+"/a.txt")+35] ^= 0xff // inside the compressed data of the first entry
	if res, text := f.put(base+".zip", broken); res.StatusCode != 400 || !strings.HasPrefix(text, "invalid module zip: ") {
		t.Errorf("a zip with corrupt data: %d %q", res.StatusCode, text)
	}

	// Nothing of all this was stored.
	versions, err := ListVersions(t.Context(), f.env.Pool, "go")
	if err != nil || len(versions) != 0 {
		t.Errorf("refused publishes left rows: %+v %v", versions, err)
	}
	if n, _, err := f.env.Deps.Volume.TreeSize("go"); err != nil && !errors.Is(err, os.ErrNotExist) || n != 0 {
		t.Errorf("refused publishes left %d files on the volume (%v)", n, err)
	}

	// Who may publish: only a CI run. The guard answers before the routes,
	// also for a repository that does not exist.
	for name, bearer := range map[string]string{"an agent": f.agent, "an admin": f.env.Idp.Admin(t), "a system service": f.env.Idp.System(t)} {
		res, body := f.send("PUT", f.env.URL+Mount+"/nope/x", bearer, goMod(m))
		if res.StatusCode != 403 || !strings.HasPrefix(body, "only a CI run publishes; ") || !strings.HasSuffix(body, "\n") || res.Header.Get("Connection") != "close" && !res.Close {
			t.Errorf("a publish by %s: %d %q", name, res.StatusCode, body)
		}
	}
}

// The zip of a version may come without go.mod, and pairs then with any .mod.
func TestZipWithoutGoMod(t *testing.T) {
	f := start(t, testkit.Options{})
	m, v := prefix+"/bare", "v1.0.0"
	if res, body := f.put(at(m, v)+".zip", zipOf(m, v, "a.go", "package a\n", "dir/", "")); res.StatusCode != 201 {
		t.Fatalf("a zip without go.mod: %d %q", res.StatusCode, body)
	}
	if res, body := f.put(at(m, v)+".mod", goMod(m)); res.StatusCode != 201 {
		t.Fatalf("its .mod: %d %q", res.StatusCode, body)
	}
}

func TestCrossFileCheck(t *testing.T) {
	f := start(t, testkit.Options{})
	m := prefix + "/cross"
	differs := "the zip's go.mod differs from the published .mod"
	// The .mod first, then a zip with another go.mod.
	f.put(at(m, "v1.0.0")+".mod", goMod(m))
	res, body := f.put(at(m, "v1.0.0")+".zip", moduleZip(m, "v1.0.0", "example.com/a v1.0.0"))
	wantError(t, "a mismatched zip after the .mod", res, body, 400, differs)
	// The zip first, then another .mod.
	f.put(at(m, "v1.0.1")+".zip", moduleZip(m, "v1.0.1"))
	res, body = f.put(at(m, "v1.0.1")+".mod", goMod(m, "example.com/a v1.0.0"))
	wantError(t, "a mismatched .mod after the zip", res, body, 400, differs)
	// Neither version became visible, and the right second file is still accepted.
	if res, _ := f.get("/go/" + m + "/@v/list"); res.StatusCode != 404 {
		t.Errorf("list after refused files: %d", res.StatusCode)
	}
	if res, body := f.put(at(m, "v1.0.0")+".zip", moduleZip(m, "v1.0.0")); res.StatusCode != 201 {
		t.Errorf("the right zip: %d %q", res.StatusCode, body)
	}
}

func TestImmutability(t *testing.T) {
	f := start(t, testkit.Options{})
	m, v := prefix+"/fixed", "v1.0.0"
	mod, zipped := f.publishVersion(m, v)
	info := []byte(`{"Version":"v1.0.0"}`)
	f.put(at(m, v)+".info", info)
	stored, _ := ListVersions(t.Context(), f.env.Pool, "go")
	// The same bytes again: 201, as a first publish.
	for kind, body := range map[string][]byte{"mod": mod, "zip": zipped, "info": info} {
		if res, text := f.put(at(m, v)+"."+kind, body); res.StatusCode != 201 || text != "stored\n" {
			t.Errorf("the same .%s again: %d %q", kind, res.StatusCode, text)
		}
	}
	// Other bytes: 403, not 409.
	for kind, body := range map[string][]byte{
		"mod":  append(goMod(m), "// changed\n"...),
		"zip":  zipOf(m, v, "go.mod", string(goMod(m)), "other.go", "package other\n"),
		"info": []byte(`{"Version":"v1.0.0","Time":"2026-01-01T00:00:00Z"}`),
	} {
		res, text := f.put(at(m, v)+"."+kind, body)
		wantError(t, "other bytes for the ."+kind, res, text, 403, "cannot publish over the existing ."+kind+" of "+m+"@"+v+" — a published version is immutable; publish a new version")
	}
	if res, body := f.get(at(m, v) + ".mod"); res.StatusCode != 200 || body != string(mod) {
		t.Errorf("the .mod after refused publishes: %d", res.StatusCode)
	}
	// A second publish of the same bytes does not move the stored time.
	again, _ := ListVersions(t.Context(), f.env.Pool, "go")
	for i, file := range stored[0].Files {
		if !file.StoredAt.Equal(again[0].Files[i].StoredAt) || !file.CreatedAt.Equal(again[0].Files[i].CreatedAt) {
			t.Errorf("the .%s moved in time", file.Kind)
		}
	}
}

func TestContentHash(t *testing.T) {
	f := start(t, testkit.Options{})
	m, v := prefix+"/hashed", "v1.0.0"
	const one, two = "v1:sha256:" + "aaaa", "v1:sha256:" + "bbbb"
	mod, zipped := goMod(m), moduleZip(m, v)
	// On a .mod the header is checked and then ignored.
	if res, _ := f.put(at(m, v)+".mod", mod, contenthash.Header, two); res.StatusCode != 201 {
		t.Fatal("a .mod with a content hash")
	}
	if _, recorded, _ := contenthash.Lookup(t.Context(), f.env.Pool, "go", "go", m, v); recorded {
		t.Error("the hash of a .mod publish was recorded")
	}
	// A zip without the header records nothing; the same zip again with one records it.
	if res, _ := f.put(at(m, v)+".zip", zipped); res.StatusCode != 201 {
		t.Fatal("the zip")
	}
	if res, body := f.put(at(m, v)+".zip", zipped, contenthash.Header, one); res.StatusCode != 201 {
		t.Fatalf("the same zip with a hash: %d %q", res.StatusCode, body)
	}
	if hash, recorded, err := contenthash.Lookup(t.Context(), f.env.Pool, "go", "go", m, v); err != nil || !recorded || hash != one {
		t.Errorf("recorded hash: %q %v %v", hash, recorded, err)
	}
	// The same value again passes; another value is a 409, and the zip stays.
	if res, _ := f.put(at(m, v)+".zip", zipped, contenthash.Header, one); res.StatusCode != 201 {
		t.Errorf("the same hash again: %d", res.StatusCode)
	}
	res, body := f.put(at(m, v)+".zip", zipped, contenthash.Header, two)
	wantError(t, "another hash", res, body, 409, m+"@"+v+" already records content hash "+one+"; this upload says "+two)
	if res, _ := f.get(at(m, v) + ".zip"); res.StatusCode != 200 {
		t.Errorf("the zip after the 409: %d", res.StatusCode)
	}
	// A first publish with a hash, then a conflict: the 409 comes after the zip is stored.
	v2 := "v1.0.1"
	f.put(at(m, v2)+".mod", mod)
	if res, _ := f.put(at(m, v2)+".zip", moduleZip(m, v2), contenthash.Header, one); res.StatusCode != 201 {
		t.Fatal("a first zip with a hash")
	}
}

// The GC deletes a version while one of its files is being published: 409.
func TestRemovedDuringThePublish(t *testing.T) {
	f := start(t, testkit.Options{})
	m, v := prefix+"/racing", "v1.0.0"
	if res, _ := f.put(at(m, v)+".mod", goMod(m)); res.StatusCode != 201 {
		t.Fatal("the .mod")
	}
	ctx := t.Context()
	tx, err := f.env.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx, "select 1 from gomod_version where module_path = $1 for update", m); err != nil {
		t.Fatal(err)
	}
	type answer struct {
		status int
		body   string
	}
	done := make(chan answer, 1)
	go func() {
		res, body := f.put(at(m, v)+".zip", moduleZip(m, v))
		done <- answer{res.StatusCode, body}
	}()
	// Wait until the publish stands at the version's lock, which this
	// transaction holds. The server is shared with other test processes
	// (pgtest), so a lock that anybody waits for says nothing: without the
	// pid the removal could come before the publish, which then stores a new
	// version, and rightly (qits-5195).
	holder := tx.Conn().PgConn().PID()
	for i := 0; ; i++ {
		var waiting int
		if err := f.env.Pool.QueryRow(ctx, "select count(*) from pg_stat_activity where $1::int = any(pg_blocking_pids(pid))", holder).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			break
		}
		if i > 500 {
			t.Fatal("the publish never waited on the version's lock")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := tx.Exec(ctx, "delete from gomod_version where module_path = $1", m); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	got := <-done
	if got.status != 409 || got.body != m+"@"+v+" was removed during the publish" {
		t.Errorf("a publish into a removed version: %d %q", got.status, got.body)
	}
	if _, err := os.Stat(filepath.Join(f.env.Data, "go", "go", prefix, "racing", "@v", v+".zip")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the refused zip is on the volume: %v", err)
	}
}

// The two kinds of 413: the global ceiling has no body, a kind's cap has a sentence.
func TestGlobalCeiling(t *testing.T) {
	f := start(t, testkit.Options{Config: func(c *config.Config) { c.Limits.Body = 2048 }})
	m, v := prefix+"/huge", "v1.0.0"
	body := append(goMod(m), bytes.Repeat([]byte("// padding\n"), 400)...)
	// A declared length over the ceiling.
	res, text := f.put(at(m, v)+".mod", body)
	if res.StatusCode != 413 || text != "" || !res.Close {
		t.Errorf("a declared length over the ceiling: %d %q close=%v", res.StatusCode, text, res.Close)
	}
	// A chunked body that passes the ceiling while it streams.
	req, _ := http.NewRequest("PUT", f.env.URL+Mount+at(m, v)+".mod", io.MultiReader(bytes.NewReader(body)))
	req.Header.Set("Authorization", "Bearer "+f.ci)
	res, text = f.env.Do(t, req)
	if res.StatusCode != 413 || text != "" {
		t.Errorf("a chunked body over the ceiling: %d %q", res.StatusCode, text)
	}
	if versions, _ := ListVersions(t.Context(), f.env.Pool, "go"); len(versions) != 0 {
		t.Errorf("an upload over the ceiling left rows: %+v", versions)
	}
}

// The content-hash read route (internal/contenthash) learns from this
// family which versions exist and which is the newest.
func TestContentHashReadRoute(t *testing.T) {
	env := testkit.Start(t, testkit.Options{Families: []app.Family{repositories.Family(), Family(), contenthash.Family()}})
	f := &fixture{t, env, env.Idp.CIRun(t), env.Idp.Agent(t)}
	m := prefix + "/Read/lib"
	const hash = "v1:sha256:" + "c0ffee"
	f.put(at(m, "v0.20261204.81632")+".mod", goMod(m))
	f.put(at(m, "v0.20261204.81632")+".zip", moduleZip(m, "v0.20261204.81632"), contenthash.Header, hash)
	f.publishVersion(m, "v0.20261128.112701")      // older, no hash
	f.put(at(m, "v0.20270101.1")+".mod", goMod(m)) // newer, but not published: no zip
	f.publishVersion(m, "v0.20261205.1-rc.1")      // the highest in plain precedence
	read := func(version string) (int, string) {
		res, body := f.send("GET", f.env.URL+contenthash.Mount+"/go/"+m+"/-/"+version, f.agent, nil)
		return res.StatusCode, body
	}
	if status, body := read("v0.20261204.81632"); status != 200 || body != `{"ecosystem":"go","name":"`+m+`","version":"v0.20261204.81632","contentHash":"`+hash+`"}` {
		t.Errorf("a version with a hash: %d %s", status, body)
	}
	if status, body := read("v0.20261128.112701"); status != 200 || !strings.Contains(body, `"contentHash":null`) {
		t.Errorf("a version without a hash: %d %s", status, body)
	}
	if status, body := read("newest"); status != 200 || !strings.Contains(body, `"version":"v0.20261205.1-rc.1"`) {
		t.Errorf("newest: %d %s", status, body)
	}
	if status, _ := read("v0.20270101.1"); status != 404 {
		t.Errorf("a version with only a .mod: %d", status)
	}
}

// A platform on another domain than its sources' stores and serves the
// modules of QITS_GO_MODULE_PREFIX, and none of its own domain (qits-4823).
func TestPublishUnderAnotherModulePrefix(t *testing.T) {
	const sources, v = "qits.example.org", "v0.20261204.81632"
	f := start(t, testkit.Options{Config: func(c *config.Config) { c.GoPrefix = sources }})
	m := sources + "/qits-integrations-golib"
	for kind, body := range map[string][]byte{"mod": goMod(m), "zip": moduleZip(m, v)} {
		if res, answer := f.put(at(m, v)+"."+kind, body); res.StatusCode != 201 {
			t.Fatalf("put .%s: %d %s", kind, res.StatusCode, answer)
		}
	}
	if res, body := f.get("/go/" + m + "/@v/list"); res.StatusCode != 200 || body != v+"\n" {
		t.Fatalf("list: %d %q", res.StatusCode, body)
	}
	if res, body := f.get(at(m, v) + ".mod"); res.StatusCode != 200 || body != string(goMod(m)) {
		t.Fatalf("mod: %d %q", res.StatusCode, body)
	}
	for _, foreign := range []string{prefix + "/lib", "github.com/x/lib"} {
		res, body := f.put(at(foreign, v)+".mod", goMod(foreign))
		wantError(t, foreign, res, body, 403, foreign+" is not under the platform's module prefix "+sources)
	}
}
