package inventory_test

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/families"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

type page struct {
	Paths   []string `json:"paths"`
	Digests []string `json:"digests"`
	Next    *string  `json:"next"`
}

type world struct {
	t   *testing.T
	env *testkit.Env
}

func start(t *testing.T, java http.Handler) *world {
	t.Helper()
	return &world{t: t, env: testkit.Start(t, testkit.Options{Families: families.All(), Java: java})}
}

func (w *world) send(method, path, bearer string, body []byte, contentType string) (int, string) {
	w.t.Helper()
	req, err := http.NewRequest(method, w.env.URL+path, bytes.NewReader(body))
	if err != nil {
		w.t.Fatal(err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	res, out := w.env.Do(w.t, req)
	return res.StatusCode, out
}

func (w *world) publish(method, path string, body []byte, contentType string) {
	w.t.Helper()
	if status, out := w.send(method, path, w.env.Idp.CIRun(w.t), body, contentType); status != 201 {
		w.t.Fatalf("%s %s: %d %s", method, path, status, out)
	}
}

// read reads one page as the node mirror does, with qits:agent.
func (w *world) read(path string) page {
	w.t.Helper()
	status, out := w.send("GET", path, w.env.Idp.Agent(w.t), nil, "")
	if status != 200 {
		w.t.Fatalf("GET %s: %d %s", path, status, out)
	}
	var p page
	if err := json.Unmarshal([]byte(out), &p); err != nil {
		w.t.Fatalf("GET %s: %v: %s", path, err, out)
	}
	return p
}

// all reads a list to its end, limit entries a page, and returns the entries
// and the number of pages.
func (w *world) all(list string, limit int) ([]string, int) {
	w.t.Helper()
	var out []string
	after, pages := "", 0
	for {
		p := w.read(fmt.Sprintf("/artifacts/api/inventory/%s?limit=%d&after=%s", list, limit, url.QueryEscape(after)))
		pages++
		out = append(out, p.Paths...)
		out = append(out, p.Digests...)
		if p.Next == nil {
			return out, pages
		}
		after = *p.Next
		if pages > 100 {
			w.t.Fatal("the paging does not end")
		}
	}
}

func digestOf(raw []byte) string {
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// seed publishes a maven jar and pom, an npm version, a go version, a docs
// site and an image. It returns the image's three digests.
func (w *world) seed() []string {
	w.t.Helper()
	const mvn = "/artifacts/maven/maven/eu/wohlben/qits/inv/1.0/inv-1.0"
	w.publish("PUT", mvn+".jar", []byte("jar\n"), "application/java-archive")
	w.publish("PUT", mvn+".pom", []byte("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<project>\n  <modelVersion>4.0.0</modelVersion>\n"+
		"  <groupId>eu.wohlben.qits</groupId>\n  <artifactId>inv</artifactId>\n  <version>1.0</version>\n</project>\n"), "application/xml")

	tarball := []byte("not really a tarball")
	doc := `{"_id":"@inv/pkg","name":"@inv/pkg","dist-tags":{"latest":"1.0.0"},"versions":{"1.0.0":{"name":"@inv/pkg","version":"1.0.0"}},` +
		`"_attachments":{"@inv/pkg-1.0.0.tgz":{"content_type":"application/octet-stream","data":"` +
		base64.StdEncoding.EncodeToString(tarball) + `","length":` + fmt.Sprint(len(tarball)) + `}}}`
	w.publish("PUT", "/artifacts/npm/npm/@inv%2fpkg", []byte(doc), "application/json")

	const module = "qits." + testkit.Domain + "/inv"
	goMod := "module " + module + "\n\ngo 1.24\n"
	w.publish("PUT", "/artifacts/go/go/"+module+"/@v/v1.0.0.mod", []byte(goMod), "text/plain")
	var zipped bytes.Buffer
	zw := zip.NewWriter(&zipped)
	for name, content := range map[string]string{"go.mod": goMod, "inv.go": "package inv\n"} {
		f, err := zw.Create(module + "@v1.0.0/" + name)
		if err != nil {
			w.t.Fatal(err)
		}
		_, _ = io.WriteString(f, content)
	}
	if err := zw.Close(); err != nil {
		w.t.Fatal(err)
	}
	w.publish("PUT", "/artifacts/go/go/"+module+"/@v/v1.0.0.zip", zipped.Bytes(), "application/zip")

	config := []byte(`{"architecture":"amd64","os":"linux","config":{},"rootfs":{"type":"layers","diff_ids":[]}}`)
	layer := []byte("a layer")
	for _, blob := range [][]byte{config, layer} {
		w.publish("POST", "/v2/qits/inv/blobs/uploads/?digest="+digestOf(blob), blob, "application/octet-stream")
	}
	manifest := []byte(fmt.Sprintf(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json",`+
		`"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":%q,"size":%d},`+
		`"layers":[{"mediaType":"application/vnd.oci.image.layer.v1.tar+gzip","digest":%q,"size":%d}]}`,
		digestOf(config), len(config), digestOf(layer), len(layer)))
	w.publish("PUT", "/v2/qits/inv/manifests/1.0", manifest, "application/vnd.oci.image.manifest.v1+json")
	digests := []string{digestOf(config), digestOf(layer), digestOf(manifest)}
	sort.Strings(digests)
	return digests
}

func equal(t *testing.T, what string, got, want []string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("%s:\n got:\n  %s\nwant:\n  %s", what, strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

func TestTheListsNameWhatIsStoredPageByPage(t *testing.T) {
	w := start(t, nil)
	digests := w.seed()

	wantFiles := []string{
		"/artifacts/go/go/qits." + testkit.Domain + "/inv/@v/v1.0.0.info",
		"/artifacts/go/go/qits." + testkit.Domain + "/inv/@v/v1.0.0.mod",
		"/artifacts/go/go/qits." + testkit.Domain + "/inv/@v/v1.0.0.zip",
		"/artifacts/maven/maven/eu/wohlben/qits/inv/1.0/inv-1.0.jar",
		"/artifacts/maven/maven/eu/wohlben/qits/inv/1.0/inv-1.0.pom",
		"/artifacts/npm/npm/@inv/pkg/-/pkg-1.0.0.tgz",
	}
	// Each entry is the URL path a client reads it by.
	for _, path := range wantFiles {
		if status, out := w.send("GET", path, w.env.Idp.Agent(t), nil, ""); status != 200 {
			t.Errorf("GET %s: %d %s", path, status, out)
		}
	}

	whole := w.read("/artifacts/api/inventory/files")
	equal(t, "the files on one page", whole.Paths, wantFiles)
	if whole.Next != nil {
		t.Errorf("the only page names a next: %q", *whole.Next)
	}
	paged, pages := w.all("files", 1)
	equal(t, "the files a page each", paged, wantFiles)
	if pages != len(wantFiles)+1 && pages != len(wantFiles) {
		t.Errorf("%d pages for %d files", pages, len(wantFiles))
	}

	equal(t, "the digests on one page", w.read("/artifacts/api/inventory/digests").Digests, digests)
	pagedDigests, _ := w.all("digests", 2)
	equal(t, "the digests two a page", pagedDigests, digests)
}

func TestAnEmptyStoreListsNothing(t *testing.T) {
	w := start(t, nil)
	for _, list := range []string{"files", "digests"} {
		status, out := w.send("GET", "/artifacts/api/inventory/"+list, w.env.Idp.Agent(t), nil, "")
		want := `{"` + map[string]string{"files": "paths", "digests": "digests"}[list] + `":[],"next":null}`
		if status != 200 || out != want {
			t.Errorf("%s: %d %s, want %s", list, status, out, want)
		}
	}
}

func TestTheLimitIsCheckedAndCapped(t *testing.T) {
	w := start(t, nil)
	for _, limit := range []string{"0", "-1", "x"} {
		status, out := w.send("GET", "/artifacts/api/inventory/files?limit="+limit, w.env.Idp.Agent(t), nil, "")
		if status != 400 || !strings.Contains(out, "limit") {
			t.Errorf("limit=%s: %d %s", limit, status, out)
		}
	}
	if status, out := w.send("GET", "/artifacts/api/inventory/digests?limit=100000", w.env.Idp.Agent(t), nil, ""); status != 200 {
		t.Errorf("a limit over the cap is capped: %d %s", status, out)
	}
}

func TestTheReadRolesMayReadAndNobodyElse(t *testing.T) {
	w := start(t, nil)
	for _, list := range []string{"files", "digests"} {
		path := "/artifacts/api/inventory/" + list
		for role, bearer := range map[string]string{
			app.RoleAgent: w.env.Idp.Agent(t), app.RoleAdmin: w.env.Idp.Admin(t), app.RoleSystem: w.env.Idp.System(t),
		} {
			if status, out := w.send("GET", path, bearer, nil, ""); status != 200 {
				t.Errorf("%s as %s: %d %s", path, role, status, out)
			}
		}
		if status, _ := w.send("GET", path, "", nil, ""); status != 401 {
			t.Errorf("%s with no bearer: %d", path, status)
		}
		if status, _ := w.send("GET", path, w.env.Idp.Mint(t, []string{"qits:user"}, nil), nil, ""); status != 403 {
			t.Errorf("%s as qits:user: %d", path, status)
		}
	}
}

// While the old Java service is the upstream, this store is not the whole
// store, so a list of it is not complete: both refuse, as the GC deletes
// nothing then. The old service is never asked.
func TestBothListsRefuseWhileTheUpstreamIsOn(t *testing.T) {
	asked := 0
	java := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		_, _ = io.WriteString(w, "{}")
	})
	w := start(t, java)
	for _, list := range []string{"files", "digests"} {
		status, out := w.send("GET", "/artifacts/api/inventory/"+list, w.env.Idp.Agent(t), nil, "")
		if status != 503 || !strings.Contains(out, "the inventory is not complete") || !strings.Contains(out, "QITS_ARTIFACTS_JAVA_ORIGIN=off") {
			t.Errorf("%s with the upstream on: %d %s", list, status, out)
		}
	}
	if asked != 0 {
		t.Errorf("the old service was asked %d times", asked)
	}
}
