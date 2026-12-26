package inventory_test

import (
	"archive/zip"
	"bytes"
	"context"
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
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobs"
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

func start(t *testing.T) *world {
	t.Helper()
	return &world{t: t, env: testkit.Start(t, testkit.Options{Families: families.All()})}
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
	w := start(t)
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

// upload stores a blob with the metadata of every blob repository, and returns
// the path that GET serves it under.
func (w *world) upload(repository, contentType string, body []byte) string {
	w.t.Helper()
	path := "/artifacts/api/repositories/" + repository + "/blobs"
	req, err := http.NewRequest("POST", w.env.URL+path, bytes.NewReader(body))
	if err != nil {
		w.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+w.env.Idp.CIRun(w.t))
	req.Header.Set("Content-Type", contentType)
	for _, key := range []string{"git.repository.name", "qits.path", "git.branch.name", "git.commit.hash",
		"qits.userflow.name", "qits.userflow.hash", "qits.display.name", "qits.diff.hash"} {
		req.Header.Set("X-Artifacts-Meta-"+key, "x")
	}
	for _, key := range []string{"media.resolution.width", "media.resolution.height"} {
		req.Header.Set("X-Artifacts-Meta-"+key, "1")
	}
	res, out := w.env.Do(w.t, req)
	if res.StatusCode != 201 {
		w.t.Fatalf("POST %s: %d %s", path, res.StatusCode, out)
	}
	var stored struct{ ID string }
	if err := json.Unmarshal([]byte(out), &stored); err != nil {
		w.t.Fatal(err)
	}
	return path + "/" + stored.ID
}

// qits-5367: a blob's volume path is not its URL path, and it is listed, ordered
// and paged by the URL path.
func TestTheBaselineBlobsAreListedAsTheyAreRead(t *testing.T) {
	w := start(t)
	w.seed()
	packages := w.read("/artifacts/api/inventory/files").Paths

	baselines := map[string]string{}
	var paths []string
	for i := range 5 {
		body := fmt.Sprintf(`{"baseline":%d}`, i)
		path := w.upload("ci-baselines", "application/json", []byte(body))
		baselines[path] = body
		paths = append(paths, path)
	}
	w.upload("ci-baselines", "application/json", []byte(baselines[paths[0]])) // two records, one file
	w.upload("ci-screenshots", "image/svg+xml", []byte("<svg xmlns=\"http://www.w3.org/2000/svg\"/>"))
	sort.Strings(paths)

	want := append(append([]string{}, paths...), packages...)
	equal(t, "the files on one page", w.read("/artifacts/api/inventory/files").Paths, want)
	for limit := 1; limit <= 4; limit++ {
		paged, _ := w.all("files", limit)
		equal(t, fmt.Sprintf("the files, %d a page", limit), paged, want)
	}
	for path, body := range baselines {
		if status, out := w.send("GET", path, w.env.Idp.Agent(t), nil, ""); status != 200 || out != body {
			t.Errorf("GET %s: %d %s", path, status, out)
		}
	}

	gone := paths[2]
	if had, err := blobs.Delete(context.Background(), w.env.Deps, "ci-baselines", gone[strings.LastIndex(gone, "/")+1:]); !had || err != nil {
		t.Fatalf("deleting a blob: %v, %v", had, err)
	}
	left := append(append(append([]string{}, paths[:2]...), paths[3:]...), packages...)
	equal(t, "the files without the deleted blob", w.read("/artifacts/api/inventory/files").Paths, left)
	// A node may hold the deleted entry as its cursor.
	equal(t, "the files after the deleted blob",
		w.read("/artifacts/api/inventory/files?after="+url.QueryEscape(gone)).Paths, left[2:])
}

func TestAnEmptyStoreListsNothing(t *testing.T) {
	w := start(t)
	for _, list := range []string{"files", "digests"} {
		status, out := w.send("GET", "/artifacts/api/inventory/"+list, w.env.Idp.Agent(t), nil, "")
		want := `{"` + map[string]string{"files": "paths", "digests": "digests"}[list] + `":[],"next":null}`
		if status != 200 || out != want {
			t.Errorf("%s: %d %s, want %s", list, status, out, want)
		}
	}
}

func TestTheLimitIsCheckedAndCapped(t *testing.T) {
	w := start(t)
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
	w := start(t)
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
