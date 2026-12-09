package sbom

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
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

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/config"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

func start(t *testing.T, java http.Handler, cfg func(*config.Config)) *testkit.Env {
	t.Helper()
	return testkit.Start(t, testkit.Options{Families: []app.Family{repositories.Family(), Family()}, Java: java, Config: cfg})
}

// send makes one request; chunked sends the body without a declared length.
func send(t *testing.T, env *testkit.Env, method, path, bearer string, body []byte, chunked bool) (*http.Response, string) {
	t.Helper()
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
		if chunked {
			r = io.MultiReader(r) // hides the length
		}
	}
	req, err := http.NewRequest(method, env.URL+path, r)
	if err != nil {
		t.Fatal(err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	return env.Do(t, req)
}

func sha(b string) string {
	sum := sha256.Sum256([]byte(b))
	return hex.EncodeToString(sum[:])
}

// bom is a small valid document; note makes its bytes differ.
func bom(spec, note string) string {
	return `{"bomFormat":"CycloneDX","specVersion":"` + spec + `","version":1,"note":"` + note + `"}`
}

var instant = regexp.MustCompile(`"\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?Z"`)

func indent(t *testing.T, compact string) string {
	t.Helper()
	var out bytes.Buffer
	if err := json.Indent(&out, []byte(compact), "", "  "); err != nil {
		t.Fatalf("not JSON: %q: %v", compact, err)
	}
	return out.String() + "\n"
}

type goldenIndex struct {
	States []struct {
		Slug       string            `json:"slug"`
		Params     map[string]string `json:"params"`
		Operations []struct {
			OperationID     string            `json:"operationId"`
			Method          string            `json:"method"`
			Path            string            `json:"path"`
			Body            json.RawMessage   `json:"body"`
			Status          int               `json:"status"`
			File            string            `json:"file"`
			ResponseHeaders map[string]string `json:"responseHeaders"`
		} `json:"operations"`
	} `json:"states"`
}

// The Java service's golden masters for this wire, replayed. A state that
// holds a document is seeded with it through the wire: the recorded document
// (getSbom.json) in compact form is byte for byte what the Java tests
// published, so the recorded digests and sizes must come out again.
func TestGoldenMasters(t *testing.T) {
	raw, err := os.ReadFile("testdata/index.json")
	if err != nil {
		t.Fatal(err)
	}
	var index goldenIndex
	if err := json.Unmarshal(raw, &index); err != nil {
		t.Fatal(err)
	}
	operations := 0
	for _, state := range index.States {
		var seed []byte
		if doc, err := os.ReadFile(filepath.Join("testdata", state.Slug, "getSbom.json")); err == nil {
			var compact bytes.Buffer
			if err := json.Compact(&compact, doc); err != nil {
				t.Fatal(err)
			}
			seed = compact.Bytes()
		}
		fill := func(template string) string {
			for k, v := range state.Params {
				template = strings.ReplaceAll(template, "{"+k+"}", v)
			}
			return template
		}
		for _, op := range state.Operations {
			operations++
			t.Run(state.Slug+"/"+op.OperationID, func(t *testing.T) {
				env := start(t, nil, nil)
				ci := env.Idp.CIRun(t)
				if seed != nil {
					if res, out := send(t, env, "PUT", fill(Mount+"/{packageType}/{packageName}/-/{version}"), ci, seed, false); res.StatusCode != 201 {
						t.Fatalf("seed: %d %s", res.StatusCode, out)
					}
				}
				var body []byte
				if len(op.Body) > 0 {
					var compact bytes.Buffer
					if err := json.Compact(&compact, op.Body); err != nil {
						t.Fatal(err)
					}
					body = compact.Bytes()
				}
				res, out := send(t, env, op.Method, fill(op.Path), ci, body, false)
				if res.StatusCode != op.Status {
					t.Fatalf("%s %s: %d %s, want %d", op.Method, fill(op.Path), res.StatusCode, out, op.Status)
				}
				for name, want := range op.ResponseHeaders {
					if got := res.Header.Get(name); got != want {
						t.Errorf("header %s: %q, want %q", name, got, want)
					}
				}
				if op.File == "" {
					return
				}
				want, err := os.ReadFile(filepath.Join("testdata", op.File))
				if err != nil {
					t.Fatal(err)
				}
				got := out
				if op.OperationID != "getSbom" { // the document itself is served as it is
					got = instant.ReplaceAllString(got, `"2026-01-01T00:00:00Z"`)
				}
				if got = indent(t, got); got != string(want) {
					t.Errorf("answer:\n%s\nwant:\n%s", got, want)
				}
			})
		}
	}
	if operations != 14 {
		t.Errorf("replayed %d operations, the Java index has 14 for this wire", operations)
	}
}

func TestPathGrammar(t *testing.T) {
	long := strings.Repeat("a", 128)
	for path, want := range map[string][3]string{
		"/maven/eu.wohlben.qits:lib/-/1.0":        {"maven", "eu.wohlben.qits:lib", "1.0"},
		"/maven/eu.wohlben.qits%3Alib/-/1.0":      {"maven", "eu.wohlben.qits:lib", "1.0"},
		"/maven/eu.wohlben.qits%3alib/-/1.0":      {"maven", "eu.wohlben.qits:lib", "1.0"},
		"/npm/@qits/ui-components/-/1.0.0-rc.1+b": {"npm", "@qits/ui-components", "1.0.0-rc.1+b"},
		"/npm/%40qits%2Fui-components/-/1.0":      {"npm", "@qits/ui-components", "1.0"},
		"/npm/%40qits%2fui-components/-/1.0":      {"npm", "@qits/ui-components", "1.0"},
		"/npm/@qits%2Fui-components/-/1.0":        {"npm", "@qits/ui-components", "1.0"},
		"/docker/qits/qits-artifacts/-/2026.1.2":  {"docker", "qits/qits-artifacts", "2026.1.2"},
		"/docker/a/b/c/d/-/1":                     {"docker", "a/b/c/d", "1"},
		"/zz/" + long + "/-/1":                    {"zz", long, "1"},
		"/daemon/qits-ci-daemon/-/" + long:        {"daemon", "qits-ci-daemon", long},
		"/go/contract-module/-/2100.101.10101":    {"go", "contract-module", "2100.101.10101"},
		"/npm/tilde~name/-/1":                     {"npm", "tilde~name", "1"},
		"/npm/@scope/@other/-/1":                  {"npm", "@scope/@other", "1"},
		"/npm/a/-/-/1":                            {}, // "-" is never a segment
		"/docker/a/b/c/d/e/-/1":                   {}, // five segments
		"/npm/a%2F-%2F1":                          {}, // the separator is literal only
		"/npm/:a/-/1":                             {}, // a colon may not start a segment
		"/npm/a/-/1/extra":                        {},
		"/npm/a/-/.1":                             {},
		"/npm/.a/-/1":                             {},
		"/n/a/-/1":                                {}, // the type is two letters at least
		"/NPM/a/-/1":                              {},
		"/npm/" + long + "a/-/1":                  {}, // 129 characters
		"/npm/a/-/" + long + "1":                  {},
		"/npm/a b/-/1":                            {},
		"/npm/a%20b/-/1":                          {},
	} {
		m := documentPath.FindStringSubmatch(Mount + path)
		var got [3]string
		if m != nil {
			name, _ := url.PathUnescape(m[2])
			got = [3]string{m[1], name, m[3]}
		}
		if got != want {
			t.Errorf("%s: %v, want %v", path, got, want)
		}
	}
	for path, want := range map[string]bool{
		"/npm/@qits/ui": true, "/npm/%40qits%2Fui": true, "/maven/g:a": true, "/npm": false, "/npm/": false, "/npm/a/b/c/d/e": false,
	} {
		if got := packagePath.MatchString(Mount + path); got != want {
			t.Errorf("package %s: %v, want %v", path, got, want)
		}
	}
	if p, err := Path("npm", "@qits/ui", "1.0"); err != nil || p != "sboms/sboms/npm/@qits/ui/-/1.0.cdx.json" {
		t.Errorf("Path: %q %v", p, err)
	}
}

func TestPublishAndRead(t *testing.T) {
	env := start(t, nil, func(c *config.Config) { c.Limits.SBOM = 200; c.Limits.Body = 1000 })
	ci, agent := env.Idp.CIRun(t), env.Idp.Agent(t)
	ctx := t.Context()
	document := bom("1.6", "<first> & co")
	digest := sha(document)
	doc := Mount + "/maven/eu.wohlben.qits:lib/-/1.0"

	// Who may publish: only a CI run. The refusal is plain text with a newline.
	for name, bearer := range map[string]string{"an agent": agent, "an admin": env.Idp.Admin(t), "a service": env.Idp.System(t)} {
		res, out := send(t, env, "PUT", doc, bearer, []byte(document), false)
		if res.StatusCode != 403 || !strings.HasPrefix(out, "only a CI run publishes; ") || !strings.HasSuffix(out, "\n") ||
			res.Header.Get("Content-Type") != "text/plain; charset=utf-8" || res.Header.Get("Www-Authenticate") != "" {
			t.Errorf("%s publishes: %d %q %v", name, res.StatusCode, out, res.Header)
		}
	}
	if res, _ := send(t, env, "PUT", doc, "", []byte(document), false); res.StatusCode != 401 {
		t.Errorf("a publish without a token: %d", res.StatusCode)
	}
	if all, _ := List(ctx, env.Pool, Repository); len(all) != 0 {
		t.Fatalf("a refused publish stored something: %+v", all)
	}

	// The publish and its receipt.
	res, out := send(t, env, "PUT", doc, ci, []byte(document), false)
	if res.StatusCode != 201 || res.Header.Get("Content-Type") != "application/json; charset=utf-8" {
		t.Fatalf("publish: %d %s %v", res.StatusCode, out, res.Header)
	}
	receipt := fmt.Sprintf(`{"packageType":"maven","packageName":"eu.wohlben.qits:lib","version":"1.0","digest":"sha256:%s","sizeBytes":%d,"specVersion":"1.6","createdAt":"T"`, digest, len(document))
	if got := instant.ReplaceAllString(out, `"T"`); got != receipt+"}" {
		t.Errorf("receipt: %s\nwant:    %s}", got, receipt)
	}
	onDisk, err := os.ReadFile(filepath.Join(env.Data, "sboms", "sboms", "maven", "eu.wohlben.qits:lib", "-", "1.0.cdx.json"))
	if err != nil || string(onDisk) != document {
		t.Errorf("the file on the volume: %q %v", onDisk, err)
	}
	if row, err := env.Deps.Files.Get(ctx, "sboms/sboms/maven/eu.wohlben.qits:lib/-/1.0.cdx.json"); err != nil || row.Sha256 != digest || *row.PublishedBy != "ci-run-1" {
		t.Errorf("the stored_file row: %+v %v", row, err)
	}

	// The first document wins: the same bytes and other bytes both answer
	// 200 with the STORED row and alreadyPublished last. No 409.
	for _, again := range []string{document, bom("1.5", "other")} {
		res, out := send(t, env, "PUT", strings.Replace(doc, ":", "%3A", 1), ci, []byte(again), false)
		if got := instant.ReplaceAllString(out, `"T"`); res.StatusCode != 200 || got != receipt+`,"alreadyPublished":true}` {
			t.Errorf("re-publish: %d %s", res.StatusCode, got)
		}
	}

	// GET and HEAD, in both spellings of the name.
	for _, c := range [][2]string{{"GET", doc}, {"HEAD", doc}, {"GET", strings.Replace(doc, ":", "%3a", 1)}} {
		res, out := send(t, env, c[0], c[1], agent, nil, false)
		wantBody := document
		if c[0] == "HEAD" {
			wantBody = ""
		}
		if res.StatusCode != 200 || out != wantBody {
			t.Errorf("%s %s: %d %q", c[0], c[1], res.StatusCode, out)
		}
		for name, want := range map[string]string{
			"Content-Type": "application/vnd.cyclonedx+json; version=1.6", "Content-Length": fmt.Sprint(len(document)),
			"ETag": `"` + digest + `"`, "Docker-Content-Digest": "sha256:" + digest, "Cache-Control": "public, max-age=31536000, immutable",
		} {
			if got := res.Header.Get(name); got != want {
				t.Errorf("%s header %s: %q, want %q", c[0], name, got, want)
			}
		}
	}
	// A read moves accessed_at; a second read within the hour does not.
	first, _, _ := Find(ctx, env.Pool, "maven", "eu.wohlben.qits:lib", "1.0")
	if first.AccessedAt == nil {
		t.Fatal("a read did not set accessed_at")
	}
	send(t, env, "HEAD", doc, agent, nil, false)
	if second, _, _ := Find(ctx, env.Pool, "maven", "eu.wohlben.qits:lib", "1.0"); !second.AccessedAt.Equal(*first.AccessedAt) {
		t.Errorf("accessed_at moved twice within the hour")
	}

	// Every refusal, with its exact sentence.
	unknown := "unknown package type 'pypi'; this store serves daemon, docker, go, maven, npm"
	notRoute := "not a route this sbom store serves: /artifacts/sboms"
	big := []byte(bom("1.6", strings.Repeat("x", 200)))
	for _, c := range []struct {
		name, method, path string
		body               string
		chunked            bool
		status             int
		want               string
	}{
		{"an empty body", "PUT", "/npm/a/-/1", "", false, 400, "an empty body is not an sbom document"},
		{"not JSON", "PUT", "/npm/a/-/1", "<xml/>", false, 400, "the body is not a JSON document: "},
		{"a JSON array", "PUT", "/npm/a/-/1", "[1]", false, 400, "the body is not a JSON document: "},
		{"a JSON null", "PUT", "/npm/a/-/1", "null", false, 400, "the body is not a JSON document: "},
		{"no bomFormat", "PUT", "/npm/a/-/1", `{"specVersion":"1.6"}`, false, 400, `not a CycloneDX document: bomFormat must be "CycloneDX", got nothing`},
		{"a null bomFormat", "PUT", "/npm/a/-/1", `{"bomFormat":null}`, false, 400, `not a CycloneDX document: bomFormat must be "CycloneDX", got nothing`},
		{"SPDX", "PUT", "/npm/a/-/1", `{"bomFormat":"SPDX","specVersion":"1.6"}`, false, 400, `not a CycloneDX document: bomFormat must be "CycloneDX", got "SPDX"`},
		{"a number as bomFormat", "PUT", "/npm/a/-/1", `{"bomFormat":7}`, false, 400, `not a CycloneDX document: bomFormat must be "CycloneDX", got "7"`},
		{"no specVersion", "PUT", "/npm/a/-/1", `{"bomFormat":"CycloneDX"}`, false, 400, "unsupported specVersion nothing; this store accepts 1.4, 1.5, 1.6"},
		{"specVersion 1.3", "PUT", "/npm/a/-/1", `{"bomFormat":"CycloneDX","specVersion":"1.3"}`, false, 400, `unsupported specVersion "1.3"; this store accepts 1.4, 1.5, 1.6`},
		{"a number as specVersion", "PUT", "/npm/a/-/1", `{"bomFormat":"CycloneDX","specVersion":1.6}`, false, 400, `unsupported specVersion "1.6"; this store accepts 1.4, 1.5, 1.6`},
		{"over the cap", "PUT", "/npm/a/-/1", string(big), false, 413, "the sbom document exceeds qits.artifacts.sbom.max-size (200 bytes)"},
		{"over the cap, chunked", "PUT", "/npm/a/-/1", string(big), true, 413, "the sbom document exceeds qits.artifacts.sbom.max-size (200 bytes)"},
		{"over the global ceiling", "PUT", "/npm/a/-/1", strings.Repeat("x", 1001), false, 413, ""},
		{"an unknown type, PUT", "PUT", "/pypi/a/-/1", bom("1.6", ""), false, 400, unknown},
		{"an unknown type, GET", "GET", "/pypi/a/-/1", "", false, 400, unknown},
		{"an unknown type, list", "GET", "/pypi/a", "", false, 400, unknown},
		{"a type outside the grammar", "GET", "/NPM/a/-/1", "", false, 404, notRoute + "/NPM/a/-/1"},
		{"no such document", "GET", "/npm/a/-/1", "", false, 404, "no such sbom document: npm a version 1"},
		{"no such document, encoded name", "GET", "/npm/@s%2Fn/-/1", "", false, 404, "no such sbom document: npm @s/n version 1"},
		{"no such document, encoded colon", "GET", "/maven/g%3Aa/-/1", "", false, 404, "no such sbom document: maven g:a version 1"},
		{"no such document, HEAD", "HEAD", "/npm/a/-/1", "", false, 404, ""},
		{"no such package", "GET", "/npm/a", "", false, 404, "no such sbom package: npm a"},
		{"HEAD of a package", "HEAD", "/maven/eu.wohlben.qits:lib", "", false, 404, ""},
		{"DELETE", "DELETE", "/maven/eu.wohlben.qits:lib/-/1.0", "", false, 405, "this sbom store does not implement delete"},
		{"the bare mount", "GET", "", "", false, 404, notRoute},
		{"only a type", "GET", "/npm", "", false, 404, notRoute + "/npm"},
		{"POST", "POST", "/npm/a/-/1", bom("1.6", ""), false, 404, notRoute + "/npm/a/-/1"},
		{"PUT of a package", "PUT", "/npm/a", bom("1.6", ""), false, 404, notRoute + "/npm/a"},
	} {
		bearer := agent
		if c.method == "PUT" {
			bearer = ci
		}
		var body []byte
		if c.method == "PUT" || c.method == "POST" {
			body = []byte(c.body)
		}
		res, out := send(t, env, c.method, Mount+c.path, bearer, body, c.chunked)
		ok := out == c.want
		if strings.HasSuffix(c.want, ": ") { // the parser's own words follow
			ok = strings.HasPrefix(out, c.want) && len(out) > len(c.want)
		}
		if res.StatusCode != c.status || !ok {
			t.Errorf("%s: %d %q, want %d %q", c.name, res.StatusCode, out, c.status, c.want)
		}
		if c.want != "" && res.Header.Get("Content-Type") != "text/plain; charset=utf-8" {
			t.Errorf("%s: Content-Type %q", c.name, res.Header.Get("Content-Type"))
		}
	}
	if all, _ := List(ctx, env.Pool, Repository); len(all) != 1 {
		t.Errorf("a refused publish left a row: %+v", all)
	}
	if left, _ := os.ReadDir(filepath.Join(env.Data, ".tmp")); len(left) != 0 {
		t.Errorf("temp files left: %v", left)
	}

	// The listing: newest first, the Java key order.
	time.Sleep(2 * time.Millisecond)
	second := bom("1.4", "second")
	if res, out := send(t, env, "PUT", Mount+"/maven/eu.wohlben.qits:lib/-/2.0", ci, []byte(second), true); res.StatusCode != 201 {
		t.Fatalf("a chunked publish: %d %s", res.StatusCode, out)
	}
	res, out = send(t, env, "GET", Mount+"/maven/eu.wohlben.qits%3Alib", agent, nil, false)
	wantList := fmt.Sprintf(`{"packageType":"maven","packageName":"eu.wohlben.qits:lib","versions":[`+
		`{"version":"2.0","createdAt":"T","sizeBytes":%d,"specVersion":"1.4","digest":"sha256:%s"},`+
		`{"version":"1.0","createdAt":"T","sizeBytes":%d,"specVersion":"1.6","digest":"sha256:%s"}]}`, len(second), sha(second), len(document), digest)
	if got := instant.ReplaceAllString(out, `"T"`); res.StatusCode != 200 || got != wantList || res.Header.Get("Content-Type") != "application/json; charset=utf-8" {
		t.Errorf("listing: %d %s\nwant: %s", res.StatusCode, got, wantList)
	}
	// The listing does not count as a read.
	if e, _, _ := Find(ctx, env.Pool, "maven", "eu.wohlben.qits:lib", "2.0"); e.AccessedAt != nil {
		t.Error("the listing moved accessed_at")
	}

	// The Go API for the GC and the explorer.
	send(t, env, "PUT", Mount+"/npm/@qits/ui/-/1.0", ci, []byte(document), false) // the same bytes under another identity
	all, err := List(ctx, env.Pool, Repository)
	if err != nil || len(all) != 3 || all[0].PackageName != "eu.wohlben.qits:lib" || all[0].Version != "2.0" || all[0].StoredAt.IsZero() ||
		all[2].Path != "sboms/sboms/npm/@qits/ui/-/1.0.cdx.json" || all[2].Source != "publish" {
		t.Errorf("List: %+v %v", all, err)
	}
	if v, _ := Versions(ctx, env.Pool, "maven", "eu.wohlben.qits:lib"); len(v) != 2 || v[0].Version != "2.0" || v[0].SpecVersion != "1.4" {
		t.Errorf("Versions: %+v", v)
	}
	if items, size, err := env.Deps.CounterOf("SBOMS")(ctx, Repository); err != nil || items != 3 || size != int64(len(document)+len(second)) {
		t.Errorf("counter: %d items, %d bytes, %v", items, size, err)
	}
	if ok, err := Delete(ctx, env.Deps, "npm", "@qits/ui", "1.0"); !ok || err != nil {
		t.Fatalf("Delete: %v %v", ok, err)
	}
	if ok, _ := Delete(ctx, env.Deps, "npm", "@qits/ui", "1.0"); ok {
		t.Error("Delete of a document that is gone says it was there")
	}
	if has, _ := Has(ctx, env.Pool, "npm", "@qits/ui", "1.0"); has {
		t.Error("the row is still there after Delete")
	}
	if _, err := os.Stat(filepath.Join(env.Data, "sboms", "sboms", "npm")); !os.IsNotExist(err) {
		t.Errorf("the file or its directories after Delete: %v", err)
	}
	if res, _ := send(t, env, "PUT", Mount+"/npm/@qits/ui/-/1.0", ci, []byte(second), false); res.StatusCode != 201 {
		t.Errorf("re-publish after Delete: %d", res.StatusCode)
	}
}

// The route itself takes every spelling the Java grammar has, also a name
// with "@" and "/" both encoded (what pact-jvm sends) and a docker name with
// an encoded slash. The shared gate in front refuses those two spellings
// today with its own 400, so this test calls the handler without the gate.
func TestEncodedNamesBehindTheGate(t *testing.T) {
	env := start(t, nil, nil)
	h := &handler{env.Deps}
	for path, want := range map[string]string{
		"/npm/%40s%2Fn/-/1":       "no such sbom document: npm @s/n version 1",
		"/docker/qits%2Fapp/-/1":  "no such sbom document: docker qits/app version 1",
		"/docker/qits%2Fapp":      "no such sbom package: docker qits/app",
		"/maven/eu.x%3Alib/-/1.0": "no such sbom document: maven eu.x:lib version 1.0",
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", Mount+path, nil))
		if w.Code != 404 || w.Body.String() != want {
			t.Errorf("%s: %d %q, want 404 %q", path, w.Code, w.Body, want)
		}
	}
	for _, path := range []string{"/npm/%40s%2Fn/-/1", "/docker/qits%2Fapp/-/1"} {
		if res, _ := send(t, env, "GET", Mount+path, env.Idp.Agent(t), nil, false); res.StatusCode != 400 {
			t.Logf("the gate now admits %s (%d): move its cases into the wire tests", path, res.StatusCode)
		}
	}
}

// Without the repository row every route answers the Java service's 404,
// after the type check.
func TestRepositoryRowMissing(t *testing.T) {
	env := testkit.Start(t, testkit.Options{Families: []app.Family{Family()}})
	want := `no such sbom repository 'sboms'; create it with PUT /artifacts/api/repositories/sboms {"type":"sboms"}`
	for _, path := range []string{"/npm/a/-/1", "/npm/a"} {
		if res, out := send(t, env, "GET", Mount+path, env.Idp.Agent(t), nil, false); res.StatusCode != 404 || out != want {
			t.Errorf("GET %s: %d %q", path, res.StatusCode, out)
		}
	}
	if res, out := send(t, env, "PUT", Mount+"/npm/a/-/1", env.Idp.CIRun(t), []byte(bom("1.6", "")), false); res.StatusCode != 404 || out != want {
		t.Errorf("PUT: %d %q", res.StatusCode, out)
	}
	if res, _ := send(t, env, "GET", Mount+"/pypi/a", env.Idp.Agent(t), nil, false); res.StatusCode != 400 {
		t.Errorf("the type check comes first: %d", res.StatusCode)
	}
}

// Many publishers of one identity at once: one gets 201, every other one
// gets 200 with the winner's row. Never a 500.
func TestTwoWritersOverHTTP(t *testing.T) {
	env := start(t, nil, nil)
	ci := env.Idp.CIRun(t)
	const writers = 8
	var wg sync.WaitGroup
	statuses, bodies := make([]int, writers), make([]string, writers)
	for i := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, out := send(t, env, "PUT", Mount+"/npm/racer/-/1.0", ci, []byte(bom("1.6", fmt.Sprint(i))), false)
			statuses[i], bodies[i] = res.StatusCode, out
		}()
	}
	wg.Wait()
	e, ok, err := Find(t.Context(), env.Pool, "npm", "racer", "1.0")
	if err != nil || !ok {
		t.Fatalf("no row after the race: %v", err)
	}
	created := 0
	for i, s := range statuses {
		if !strings.Contains(bodies[i], `"digest":"sha256:`+e.SHA256+`"`) {
			t.Errorf("writer %d does not describe the stored row: %d %s", i, s, bodies[i])
		}
		switch {
		case s == 201 && !strings.Contains(bodies[i], "alreadyPublished"):
			created++
		case s == 200 && strings.HasSuffix(bodies[i], `,"alreadyPublished":true}`):
		default:
			t.Errorf("writer %d: %d %s", i, s, bodies[i])
		}
	}
	if created != 1 {
		t.Errorf("%d writers won, want 1: %v", created, statuses)
	}
	if _, out := send(t, env, "GET", Mount+"/npm/racer/-/1.0", ci, nil, false); sha(out) != e.SHA256 {
		t.Errorf("the served bytes are not the row's")
	}
}

// Two processes on one volume and one database (a deploy): each has its own
// view of the volume. Both store the same identity at once.
func TestTwoProcesses(t *testing.T) {
	env := start(t, nil, nil)
	ctx := t.Context()
	otherVolume, err := blobfs.Open(env.Data)
	if err != nil {
		t.Fatal(err)
	}
	other := *env.Deps
	other.Volume, other.Files = otherVolume, &files.Files{Volume: otherVolume, DB: env.Pool}
	views := []*handler{{env.Deps}, {&other}}
	for round := range 20 {
		id := identity{"docker", "qits/twin", fmt.Sprintf("1.%d", round)}
		outcomes := make([]files.Outcome, 2)
		errs := make([]error, 2)
		var wg sync.WaitGroup
		for i, h := range views {
			wg.Add(1)
			go func() {
				defer wg.Done()
				temp, err := h.d.Volume.Stage(ctx, strings.NewReader(bom("1.6", fmt.Sprint(i))), blobfs.WriteOptions{})
				if err != nil {
					errs[i] = err
					return
				}
				outcomes[i], _, errs[i] = storeDocument(ctx, h.d, temp, id, "1.6", time.Now(), files.SourcePublish, "ci")
			}()
		}
		wg.Wait()
		if errs[0] != nil || errs[1] != nil {
			t.Fatalf("round %d: %v %v", round, errs[0], errs[1])
		}
		if (outcomes[0] == files.Created) == (outcomes[1] == files.Created) {
			t.Fatalf("round %d: outcomes %v, want exactly one Created", round, outcomes)
		}
		e, ok, _ := Find(ctx, env.Pool, id.packageType, id.name, id.version)
		onDisk, err := os.ReadFile(filepath.Join(env.Data, filepath.FromSlash(e.Path)))
		if !ok || err != nil || sha(string(onDisk)) != e.SHA256 {
			t.Fatalf("round %d: the file does not match the row: %+v %q %v", round, e, onDisk, err)
		}
	}
	if left, _ := os.ReadDir(filepath.Join(env.Data, ".tmp")); len(left) != 0 {
		t.Errorf("temp files left: %v", left)
	}
}

// java is a Java service that holds two documents of npm @s/n.
type java struct {
	gets, lists atomic.Int32
	// mode: "" serves; "down" answers 500; "short" sends less than it
	// declares; "unlisted" leaves the documents out of the listing.
	mode atomic.Value
}

var javaDocs = map[string]string{"1.0": bom("1.5", "java one"), "2.0": bom("1.6", "java two")}
var javaCreated = map[string]string{"1.0": "2026-01-02T03:04:05Z", "2.0": "2026-02-03T04:05:06.123456Z"}

func (j *java) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	mode, _ := j.mode.Load().(string)
	if mode == "down" {
		http.Error(w, "boom", 500)
		return
	}
	const pkg = Mount + "/npm/@s/n"
	switch {
	case r.URL.Path == pkg:
		j.lists.Add(1)
		var versions []string
		for _, v := range []string{"2.0", "1.0"} {
			if mode == "unlisted" {
				break
			}
			spec := "1.6"
			if v == "1.0" {
				spec = "1.5"
			}
			versions = append(versions, fmt.Sprintf(`{"version":"%s","createdAt":"%s","sizeBytes":%d,"specVersion":"%s","digest":"sha256:%s"}`,
				v, javaCreated[v], len(javaDocs[v]), spec, sha(javaDocs[v])))
		}
		if versions == nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = io.WriteString(w, `{"packageType":"npm","packageName":"@s/n","versions":[`+strings.Join(versions, ",")+`]}`)
	case strings.HasPrefix(r.URL.Path, pkg+"/-/") && javaDocs[strings.TrimPrefix(r.URL.Path, pkg+"/-/")] != "":
		doc := javaDocs[strings.TrimPrefix(r.URL.Path, pkg+"/-/")]
		j.gets.Add(1)
		w.Header().Set("Content-Type", "application/vnd.cyclonedx+json; version=1.6")
		w.Header().Set("Content-Length", fmt.Sprint(len(doc)))
		if mode == "short" {
			doc = doc[:10]
		}
		_, _ = io.WriteString(w, doc)
	default:
		http.NotFound(w, r)
	}
}

func TestUpstream(t *testing.T) {
	old := &java{}
	env := start(t, old, nil)
	ci, agent := env.Idp.CIRun(t), env.Idp.Agent(t)
	ctx := t.Context()
	// Every spelling of a name reaches the Java service with plain slashes.
	one, two, pkg := Mount+"/npm/@s%2Fn/-/1.0", Mount+"/npm/@s/n/-/2.0", Mount+"/npm/@s%2fn"
	stored := func() int {
		all, _ := List(ctx, env.Pool, Repository)
		return len(all)
	}
	bad := "the Java artifact service could not answer this request"

	// Absent here and there: the family's own 404s.
	if res, out := send(t, env, "GET", Mount+"/npm/none/-/1.0", agent, nil, false); res.StatusCode != 404 || out != "no such sbom document: npm none version 1.0" {
		t.Errorf("absent everywhere: %d %q", res.StatusCode, out)
	}
	if res, out := send(t, env, "GET", Mount+"/npm/none", agent, nil, false); res.StatusCode != 404 || out != "no such sbom package: npm none" {
		t.Errorf("a package absent everywhere: %d %q", res.StatusCode, out)
	}
	// The Java service is down: 502 on every route, never a 404, and a
	// publish is refused.
	old.mode.Store("down")
	for _, c := range [][2]string{{"GET", one}, {"HEAD", one}, {"GET", pkg}} {
		if res, out := send(t, env, c[0], c[1], agent, nil, false); res.StatusCode != 502 || (c[0] == "GET" && out != bad) {
			t.Errorf("%s %s with the Java service down: %d %q", c[0], c[1], res.StatusCode, out)
		}
	}
	if res, out := send(t, env, "PUT", one, ci, []byte(bom("1.6", "mine")), false); res.StatusCode != 502 || out != bad {
		t.Errorf("a publish with the Java service down: %d %q", res.StatusCode, out)
	}
	// A broken body, and a document the listing does not name: 502, nothing stored.
	for _, mode := range []string{"short", "unlisted"} {
		old.mode.Store(mode)
		if res, out := send(t, env, "GET", one, agent, nil, false); res.StatusCode != 502 || out != bad {
			t.Errorf("mode %s: %d %q", mode, res.StatusCode, out)
		}
	}
	if stored() != 0 {
		t.Fatal("something was stored while the Java service could not answer")
	}
	if left, _ := os.ReadDir(filepath.Join(env.Data, ".tmp")); len(left) != 0 {
		t.Errorf("temp files left: %v", left)
	}
	old.mode.Store("")
	env.Deps.Upstream.Resume() // the failures above paused the listings

	// Miss, then copy: the document is stored first and answered from here.
	res, out := send(t, env, "GET", one, agent, nil, false)
	if res.StatusCode != 200 || out != javaDocs["1.0"] || res.Header.Get("Content-Type") != "application/vnd.cyclonedx+json; version=1.5" ||
		res.Header.Get("Docker-Content-Digest") != "sha256:"+sha(javaDocs["1.0"]) {
		t.Fatalf("copy on read: %d %q %v", res.StatusCode, out, res.Header)
	}
	e, ok, _ := Find(ctx, env.Pool, "npm", "@s/n", "1.0")
	want, _ := time.Parse(time.RFC3339Nano, javaCreated["1.0"])
	if !ok || e.Source != "upstream" || e.SpecVersion != "1.5" || !e.CreatedAt.Equal(want) || e.SHA256 != sha(javaDocs["1.0"]) {
		t.Fatalf("the copied row: %+v", e)
	}
	if row, err := env.Deps.Files.Get(ctx, e.Path); err != nil || row.Source != files.SourceUpstream || row.PublishedBy != nil {
		t.Errorf("the copied stored_file row: %+v %v", row, err)
	}
	// The second read is local.
	gets := old.gets.Load()
	if res, out := send(t, env, "HEAD", one, agent, nil, false); res.StatusCode != 200 || out != "" || old.gets.Load() != gets {
		t.Errorf("the second read: %d (asked the Java service %d times)", res.StatusCode, old.gets.Load()-gets)
	}

	// A publish over a Java-only document: 200 with the Java row, which is
	// now stored here.
	res, out = send(t, env, "PUT", two, ci, []byte(bom("1.6", "mine")), false)
	wantRow := fmt.Sprintf(`{"packageType":"npm","packageName":"@s/n","version":"2.0","digest":"sha256:%s","sizeBytes":%d,"specVersion":"1.6","createdAt":"%s","alreadyPublished":true}`,
		sha(javaDocs["2.0"]), len(javaDocs["2.0"]), javaCreated["2.0"])
	if res.StatusCode != 200 || out != wantRow {
		t.Errorf("a publish over a Java-only document: %d %s\nwant: %s", res.StatusCode, out, wantRow)
	}
	if _, out := send(t, env, "GET", two, agent, nil, false); out != javaDocs["2.0"] {
		t.Errorf("the document after the refused publish: %q", out)
	}

	// The listing is the union: a version only here, a copied one, and
	// (after its local copy is deleted) one only the Java service holds.
	mine := bom("1.4", "mine")
	if res, out := send(t, env, "PUT", Mount+"/npm/@s/n/-/3.0", ci, []byte(mine), false); res.StatusCode != 201 {
		t.Fatalf("a new version with the upstream on: %d %s", res.StatusCode, out)
	}
	if ok, err := Delete(ctx, env.Deps, "npm", "@s/n", "1.0"); !ok || err != nil {
		t.Fatal(ok, err)
	}
	res, out = send(t, env, "GET", pkg, agent, nil, false)
	entry := func(v, at, doc, spec string) string {
		return fmt.Sprintf(`{"version":"%s","createdAt":"%s","sizeBytes":%d,"specVersion":"%s","digest":"sha256:%s"}`, v, at, len(doc), spec, sha(doc))
	}
	wantList := `{"packageType":"npm","packageName":"@s/n","versions":[` + entry("3.0", "T", mine, "1.4") + "," +
		entry("2.0", javaCreated["2.0"], javaDocs["2.0"], "1.6") + "," + entry("1.0", javaCreated["1.0"], javaDocs["1.0"], "1.5") + "]}"
	got := strings.Replace(out, instant.FindString(out), `"T"`, 1) // the first instant is the new version's
	if res.StatusCode != 200 || got != wantList {
		t.Errorf("the union listing: %d %s\nwant: %s", res.StatusCode, got, wantList)
	}
	// A package only the Java service holds is listed too.
	if all, _ := List(ctx, env.Pool, Repository); len(all) != 2 {
		t.Errorf("the listing stored something: %+v", all)
	}
}
