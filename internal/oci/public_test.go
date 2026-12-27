package oci

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/tarball"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

func publicDo(t *testing.T, base, method, path string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, base+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	// As the guard of publicclaim sets it.
	req.Host = "public.qits." + testkit.Domain
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res, raw
}

// pushCompanion pushes the fake companion images: an older release, the
// newest release as an index (amd64 and arm64), a release that sorts above
// the newest as text but below it as numbers, and tags that are no release.
// It returns the amd64 image of the newest release.
func pushCompanion(t *testing.T, env *testkit.Env) v1.Image {
	t.Helper()
	ci := env.Idp.CIRun(t)
	repo := hostOf(env.URL) + "/" + PublicRepository + "/" + PublicImage
	amd64 := image(t, layer(t, 2048), layer(t, 3000))
	arm64 := image(t, layer(t, 1024), layer(t, 1024))
	mustPush(t, image(t, layer(t, 512)), repo+":2026.1219.235959", as(ci))
	mustPush(t, image(t, layer(t, 512)), repo+":2026.1220.99999", as(ci))
	if err := pushIndex(indexOf(t, amd64, arm64), repo+":2026.1220.100000", ci); err != nil {
		t.Fatal(err)
	}
	mustPush(t, image(t, layer(t, 512)), repo+":latest", as(ci))
	mustPush(t, image(t, layer(t, 512)), repo+":9f2c1e0", as(ci))
	// Another image of the same repository, with a newer release: never public.
	mustPush(t, image(t, layer(t, 512)), hostOf(env.URL)+"/qits/qits-other-goservice:2026.1231.1", as(ci))
	return amd64
}

// The newest release is served as one archive that docker load reads, and
// latest.json describes exactly those bytes.
func TestPublicCompanionServesTheNewestRelease(t *testing.T) {
	env, _ := start(t, nil)
	want := pushCompanion(t, env)
	public := httptest.NewServer(Public(env.Deps))
	defer public.Close()
	domain := env.Deps.Config.Domain
	reference := "registry.qits." + domain + "/qits/qits-network-access-goservice:2026.1220.100000"

	res, raw := publicDo(t, public.URL, "GET", PublicPrefix+"/latest.json")
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != "application/json" ||
		res.Header.Get("Cache-Control") != "no-cache" || res.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("latest.json: %d %v %s", res.StatusCode, res.Header, raw)
	}
	var latest map[string]any
	if err := json.Unmarshal(raw, &latest); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{
		"name": "qits-network-access-goservice", "image": "registry.qits." + domain + "/qits/qits-network-access-goservice",
		"version": "2026.1220.100000", "reference": reference,
		"url": "https://public.qits." + domain + "/artifacts/public/companion/latest",
	} {
		if latest[k] != v {
			t.Errorf("latest.json %s: %v, want %s", k, latest[k], v)
		}
	}
	if !strings.HasPrefix(string(raw), `{"name":`) || len(latest) != 7 {
		t.Errorf("latest.json fields: %s", raw)
	}

	// url names the host the request was made at (qits-5347).
	for _, host := range []string{"public.qits." + testkit.Domain, "qits.public." + testkit.Domain + ":8443", "qits.public." + testkit.Domain} {
		req := httptest.NewRequest("GET", PublicPrefix+"/latest.json", nil)
		req.Host = host
		rec := httptest.NewRecorder()
		Public(env.Deps).ServeHTTP(rec, req)
		if want := `"url":"https://` + host + PublicPrefix + `/latest"`; rec.Code != 200 || !strings.Contains(rec.Body.String(), want) {
			t.Errorf("%s: %d %s, want %s", host, rec.Code, rec.Body, want)
		}
	}
	res, body := publicDo(t, public.URL, "GET", PublicPrefix+"/latest")
	if res.StatusCode != 200 {
		t.Fatalf("latest: %d %s", res.StatusCode, body)
	}
	sum := sha256.Sum256(body)
	if latest["sha256"] != hex.EncodeToString(sum[:]) || latest["sizeBytes"] != float64(len(body)) {
		t.Errorf("latest.json says %v / %v, the archive is %x / %d", latest["sha256"], latest["sizeBytes"], sum, len(body))
	}
	for name, v := range map[string]string{
		"Content-Type":                "application/x-tar",
		"Content-Length":              strconv.Itoa(len(body)),
		"Content-Disposition":         `attachment; filename="qits-network-access-goservice-2026.1220.100000.tar"`,
		"Cache-Control":               "no-cache",
		"Access-Control-Allow-Origin": "*",
	} {
		if got := res.Header.Get(name); got != v {
			t.Errorf("latest header %s: %q, want %q", name, got, v)
		}
	}
	if res.Header.Get("Set-Cookie") != "" {
		t.Error("the public answer sets a cookie")
	}

	// HEAD says the same, with no body.
	for _, p := range []string{"/latest", "/latest.json"} {
		head, out := publicDo(t, public.URL, "HEAD", PublicPrefix+p)
		if head.StatusCode != 200 || len(out) != 0 {
			t.Errorf("HEAD %s: %d %q", p, head.StatusCode, out)
		}
		if p == "/latest" && head.Header.Get("Content-Length") != strconv.Itoa(len(body)) {
			t.Errorf("HEAD latest Content-Length: %q", head.Header.Get("Content-Length"))
		}
	}

	// The same bytes every time, also with the sum built again.
	archiveSums.Lock()
	archiveSums.m = map[string]*archiveSum{}
	archiveSums.Unlock()
	_, again := publicDo(t, public.URL, "GET", PublicPrefix+"/latest")
	_, rawAgain := publicDo(t, public.URL, "GET", PublicPrefix+"/latest.json")
	if !bytes.Equal(body, again) || !bytes.Equal(raw, rawAgain) {
		t.Error("two requests gave different archives")
	}

	// docker load's format: manifest.json names the reference, the config and
	// the layers of the linux/amd64 image.
	entries := map[string][]byte{}
	tr := tar.NewReader(bytes.NewReader(body))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.ModTime.Unix() != 0 {
			t.Errorf("%s: mtime %v", h.Name, h.ModTime)
		}
		content, _ := io.ReadAll(tr)
		entries[h.Name] = content
	}
	var manifests []struct {
		Config   string
		RepoTags []string
		Layers   []string
	}
	if err := json.Unmarshal(entries["manifest.json"], &manifests); err != nil || len(manifests) != 1 {
		t.Fatalf("manifest.json: %s %v", entries["manifest.json"], err)
	}
	m := manifests[0]
	if len(m.RepoTags) != 1 || m.RepoTags[0] != reference {
		t.Errorf("RepoTags: %v", m.RepoTags)
	}
	wantLayers, _ := want.Layers()
	if len(m.Layers) != len(wantLayers) {
		t.Fatalf("layers: %v", m.Layers)
	}
	for i, l := range wantLayers {
		d := digestOf(t, l)
		if m.Layers[i] != "blobs/sha256/"+d.Hex {
			t.Errorf("layer %d: %s, want %s", i, m.Layers[i], d)
		}
		got := sha256.Sum256(entries[m.Layers[i]])
		if hex.EncodeToString(got[:]) != d.Hex {
			t.Errorf("layer %d: the bytes do not match %s", i, d)
		}
	}
	configName, _ := want.ConfigName()
	if m.Config != "blobs/sha256/"+configName.Hex {
		t.Errorf("config: %s, want %s", m.Config, configName)
	}
	manifestDigest := digestOf(t, want)
	if _, ok := entries["blobs/sha256/"+manifestDigest.Hex]; !ok || entries["oci-layout"] == nil ||
		!strings.Contains(string(entries["index.json"]), manifestDigest.String()) {
		t.Errorf("not an OCI layout of the amd64 manifest: %v", string(entries["index.json"]))
	}

	// A docker-archive reader loads it, by its tag, and finds the same image.
	loaded, err := tarball.Image(func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }, nil)
	if err != nil {
		t.Fatal(err)
	}
	gotConfig, err := loaded.ConfigName()
	if err != nil || gotConfig != configName {
		t.Errorf("loaded config: %v %v", gotConfig, err)
	}
	gotLayers, err := loaded.Layers()
	if err != nil || len(gotLayers) != len(wantLayers) {
		t.Fatalf("loaded layers: %d %v", len(gotLayers), err)
	}
	for i := range gotLayers {
		if digestOf(t, gotLayers[i]) != digestOf(t, wantLayers[i]) {
			t.Errorf("loaded layer %d differs", i)
		}
	}
}

// With no release, nothing is served; and nothing but the two routes is
// served under the prefix at all.
func TestPublicCompanionServesNothingElse(t *testing.T) {
	env, _ := start(t, nil)
	public := httptest.NewServer(Public(env.Deps))
	defer public.Close()
	ci := env.Idp.CIRun(t)
	repo := hostOf(env.URL) + "/" + PublicRepository + "/" + PublicImage
	// Only tags that are no release, and a release of another image.
	mustPush(t, image(t, layer(t, 512)), repo+":latest", as(ci))
	mustPush(t, image(t, layer(t, 512)), repo+":2026.1220", as(ci))
	mustPush(t, image(t, layer(t, 512)), hostOf(env.URL)+"/qits/qits-other-goservice:2026.1231.1", as(ci))
	for _, method := range []string{"GET", "HEAD"} {
		for _, p := range []string{"/latest", "/latest.json"} {
			if res, out := publicDo(t, public.URL, method, PublicPrefix+p); res.StatusCode != 404 {
				t.Errorf("%s %s with no release: %d %s", method, p, res.StatusCode, out)
			}
		}
	}

	mustPush(t, image(t, layer(t, 512)), repo+":2026.1220.1", as(ci))
	for _, c := range []struct{ method, path string }{
		{"GET", PublicPrefix},
		{"GET", PublicPrefix + "/"},
		{"GET", PublicPrefix + "/2026.1220.1"},
		{"GET", PublicPrefix + "/latest/"},
		{"GET", PublicPrefix + "/latest.jsonx"},
		{"GET", PublicPrefix + "/latest.tar"},
		{"GET", PublicPrefix + "/qits-network-access-goservice/latest"},
		{"GET", PublicPrefix + "/qits-other-goservice/latest"},
		{"GET", PublicPrefix + "/LATEST"},
		{"GET", PublicPrefix + "/%6catest"},
		{"POST", PublicPrefix + "/latest"},
		{"PUT", PublicPrefix + "/latest"},
		{"DELETE", PublicPrefix + "/latest"},
		{"OPTIONS", PublicPrefix + "/latest.json"},
		{"GET", "/v2/qits/qits-network-access-goservice/tags/list"},
		{"GET", "/artifacts/q/health/ready"},
	} {
		if res, out := publicDo(t, public.URL, c.method, c.path); res.StatusCode != http.StatusNotFound {
			t.Errorf("%s %s: %d %s, want 404", c.method, c.path, res.StatusCode, out)
		}
	}
	if res, _ := publicDo(t, public.URL, "GET", PublicPrefix+"/latest.json"); res.StatusCode != 200 {
		t.Errorf("latest.json with a release: %d", res.StatusCode)
	}
}

func TestReleaseOrder(t *testing.T) {
	for _, c := range []struct {
		l, r string
		want int
	}{
		{"2026.1220.100000", "2026.1220.99999", 1},
		{"2026.1220.1", "2026.1219.235959", 1},
		{"2026.101.1", "2026.1231.1", -1},
		{"2027.101.1", "2026.1231.235959", 1},
		{"2026.1220.010", "2026.1220.10", 0},
	} {
		got := compareRelease(c.l, c.r)
		if (got > 0) != (c.want > 0) || (got < 0) != (c.want < 0) {
			t.Errorf("compareRelease(%s, %s) = %d, want sign %d", c.l, c.r, got, c.want)
		}
	}
}
