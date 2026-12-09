package explorer_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/contenthash"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/daemons"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/docs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/explorer"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gomod"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/maven"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/npm"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/oci"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/sbom"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const api = "/artifacts/api/repositories/"

// start runs the explorer with every family it reads, behind the real gate
// and guard. java, when set, is the Java service the upstream points at.
func start(t testing.TB, java http.Handler) *testkit.Env {
	t.Helper()
	return testkit.Start(t, testkit.Options{
		Families: []app.Family{
			repositories.Family(), maven.Family(), npm.Family(), gomod.Family(), oci.Family(), docs.Family(),
			sbom.Family(), daemons.Family(), contenthash.Family(), blobs.Family(), explorer.Family(),
		},
		Java: java,
	})
}

// send makes one request with a bearer and a content type.
func send(t testing.TB, env *testkit.Env, method, path, bearer, contentType string, body []byte, headers map[string]string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, env.URL+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	for k, v := range headers {
		req.Header[k] = []string{v}
	}
	return env.Do(t, req)
}

// put publishes as a CI run through a family's real route and wants 201.
func put(t testing.TB, env *testkit.Env, method, path, contentType string, body []byte, headers map[string]string) {
	t.Helper()
	res, out := send(t, env, method, path, env.Idp.CIRun(t), contentType, body, headers)
	if res.StatusCode != 201 {
		t.Fatalf("%s %s: %d %s", method, path, res.StatusCode, out)
	}
}

// get reads an explorer route as an agent.
func get(t testing.TB, env *testkit.Env, path string) (int, string) {
	t.Helper()
	res, body := env.Request(t, "GET", path, env.Idp.Agent(t), "")
	if res.StatusCode == 200 && res.Header.Get("Content-Type") != "application/json" {
		t.Errorf("GET %s: Content-Type %q", path, res.Header.Get("Content-Type"))
	}
	return res.StatusCode, body
}

var instantRE = regexp.MustCompile(`"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d{3}|\.\d{6})?Z"`)

// frozen replaces every instant of a body with "T", so a test can compare
// the whole body, key order included.
func frozen(body string) string { return instantRE.ReplaceAllString(body, `"T"`) }

// want checks one explorer answer: 200 and the body, instants frozen.
func want(t testing.TB, env *testkit.Env, path, body string) {
	t.Helper()
	status, got := get(t, env, path)
	if status != 200 || frozen(got) != body {
		t.Errorf("GET %s:\n got %d %s\nwant 200 %s", path, status, frozen(got), body)
	}
}

func sha(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// --- what the tests publish ---

func tarGz(t testing.TB, files map[string]string) []byte {
	t.Helper()
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, name := range names {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(files[name])), ModTime: time.Unix(0, 0)}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(files[name])); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// image is a one-layer image.
type image struct{ config, layer, manifest []byte }

func (i image) digest() string { return "sha256:" + sha(i.manifest) }
func (i image) size() int      { return len(i.config) + len(i.layer) + len(i.manifest) }

const manifestType = "application/vnd.oci.image.manifest.v1+json"

func buildImage(config, layer string) image {
	manifest := fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":"sha256:%s","size":%d},"layers":[{"mediaType":"application/vnd.oci.image.layer.v1.tar+gzip","digest":"sha256:%s","size":%d}]}`,
		manifestType, sha([]byte(config)), len(config), sha([]byte(layer)), len(layer))
	return image{[]byte(config), []byte(layer), []byte(manifest)}
}

// push pushes an image to the repository "qits" under a tag.
func push(t testing.TB, env *testkit.Env, name, tag string, i image) {
	t.Helper()
	for _, blob := range [][]byte{i.config, i.layer} {
		put(t, env, "POST", "/v2/qits/"+name+"/blobs/uploads/?digest=sha256:"+sha(blob), "application/octet-stream", blob, nil)
	}
	put(t, env, "PUT", "/v2/qits/"+name+"/manifests/"+tag, manifestType, i.manifest, nil)
}

// npmTarball is the tarball of a version: package/package.json only.
func npmTarball(t testing.TB, name, version string) []byte {
	return tarGz(t, map[string]string{"package/package.json": fmt.Sprintf(`{"name":%q,"version":%q}`, name, version)})
}

// publishNpm publishes one version to the repository "npm", with tag on it
// ("" for none).
func publishNpm(t testing.TB, env *testkit.Env, name, version, tag string) []byte {
	t.Helper()
	tarball := npmTarball(t, name, version)
	shasum, integrity := sha1.Sum(tarball), sha512.Sum512(tarball)
	tags := map[string]string{}
	if tag != "" {
		tags[tag] = version
	}
	doc, err := json.Marshal(map[string]any{
		"_id": name, "name": name, "dist-tags": tags,
		"versions": map[string]any{version: map[string]any{
			"name": name, "version": version, "_id": name + "@" + version,
			"dist": map[string]string{"shasum": hex.EncodeToString(shasum[:]), "integrity": "sha512-" + base64.StdEncoding.EncodeToString(integrity[:])},
		}},
		"access": "public",
		"_attachments": map[string]any{name + "-" + version + ".tgz": map[string]any{
			"content_type": "application/octet-stream", "data": base64.StdEncoding.EncodeToString(tarball), "length": len(tarball),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	put(t, env, "PUT", "/artifacts/npm/npm/"+strings.Replace(name, "/", "%2f", 1), "application/json", doc, nil)
	return tarball
}

func publishMaven(t testing.TB, env *testkit.Env, path, content string) {
	t.Helper()
	put(t, env, "PUT", "/artifacts/maven/maven/"+path, "application/octet-stream", []byte(content), nil)
}

func publishDaemon(t testing.TB, env *testkit.Env, name, version, content string) {
	t.Helper()
	put(t, env, "PUT", "/artifacts/daemons/"+name+"/"+version, "application/octet-stream", []byte(content), nil)
}

func publishDocs(t testing.TB, env *testkit.Env, site, version string, files, meta map[string]string) {
	t.Helper()
	headers := map[string]string{}
	for k, v := range meta {
		headers["X-Artifacts-Meta-"+k] = v
	}
	put(t, env, "PUT", "/artifacts/docs/docs/"+site+"/-/"+version, "application/gzip", tarGz(t, files), headers)
}

// eventually polls until check passes: a read notes its access time after
// the answer is out.
func eventually(t testing.TB, what string, check func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if check() {
			return
		}
	}
	t.Fatalf("%s: not within 5 s", what)
}
