package mirror_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/config"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/families"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

func req(t testing.TB, method, url, token string, body []byte) (*http.Response, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	httpReq, err := http.NewRequest(method, url, r)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		httpReq.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		httpReq.Header.Set("Content-Type", "application/json")
	}
	res, err := http.DefaultClient.Do(httpReq)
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

func shaHex(b []byte) string {
	s := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(s[:])
}

func TestMirrorAPIAndSweepLifecycle(t *testing.T) {
	jarBytes := []byte("fake-jar-bytes")
	metaXML := []byte("<metadata><versioning><release>1.0.0</release></versioning></metadata>")
	layerBytes := []byte("shared-base-layer-payload")
	layerDgst := shaHex(layerBytes)
	cfgBytes := []byte(`{"architecture":"amd64","os":"linux"}`)
	cfgDgst := shaHex(cfgBytes)
	ociManifest := []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":"` + cfgDgst + `","size":` + jsonInt(len(cfgBytes)) + `},"layers":[{"mediaType":"application/vnd.oci.image.layer.v1.tar+gzip","digest":"` + layerDgst + `","size":` + jsonInt(len(layerBytes)) + `}]}`)
	ociManifestDgst := shaHex(ociManifest)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/maven/com/acme/lib/1.0.0/lib-1.0.0.jar":
			_, _ = w.Write(jarBytes)
		case "/maven/com/acme/lib/maven-metadata.xml":
			_, _ = w.Write(metaXML)
		case "/v2/library/alpine/manifests/3.21", "/v2/library/alpine/manifests/oldtag":
			w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
			w.Header().Set("Docker-Content-Digest", ociManifestDgst)
			_, _ = w.Write(ociManifest)
		case "/v2/library/alpine/blobs/" + layerDgst:
			_, _ = w.Write(layerBytes)
		case "/v2/library/alpine/blobs/" + cfgDgst:
			_, _ = w.Write(cfgBytes)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(upstream.Close)

	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	env := testkit.Start(t, testkit.Options{
		Families: families.All(),
		Config: func(c *config.Config) {
			c.Mirror.MavenUpstream = upstream.URL + "/maven"
			c.Mirror.MavenUpstreams["central"] = upstream.URL + "/maven"
			c.Mirror.OCIEndpointOverride = upstream.URL
			c.Mirror.EvictionEnabled = true
			c.Mirror.EvictionDryRun = false
		},
	})
	env.Deps.Now = func() time.Time { return now }

	admin := env.Idp.Admin(t)
	agent := env.Idp.Agent(t)
	sys := env.Idp.System(t)

	// 1. Repositories listing (/artifacts/api/mirror/repositories only; removed /mirror/api/... returns 404).
	res, body := req(t, http.MethodGet, env.URL+"/artifacts/api/mirror/repositories", admin, nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("/artifacts/api/mirror/repositories: %d %s", res.StatusCode, body)
	}
	var list struct {
		Repositories []struct {
			Name           string  `json:"name"`
			Type           string  `json:"type"`
			Upstream       *string `json:"upstream"`
			EvictionWindow *string `json:"evictionWindow"`
		} `json:"repositories"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Repositories) != 9 {
		t.Fatalf("got %d mirror repositories, want 9: %s", len(list.Repositories), body)
	}
	byName := map[string]string{}
	for _, r := range list.Repositories {
		if r.Upstream != nil {
			byName[r.Name] = *r.Upstream
		}
		if r.EvictionWindow == nil {
			t.Fatalf("repo %s missing evictionWindow", r.Name)
		}
	}
	if byName["google"] != "https://maven.google.com" || byName["hub"] != "docker.io" {
		t.Fatalf("unexpected upstreams map: %+v", byName)
	}
	if r404, _ := req(t, http.MethodGet, env.URL+"/mirror/api/repositories", admin, nil); r404.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /mirror/api/repositories: got %d, want 404", r404.StatusCode)
	}

	// 2. Upstreams listing.
	res, body = req(t, http.MethodGet, env.URL+"/artifacts/api/mirror/upstreams", agent, nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("/artifacts/api/mirror/upstreams: %d %s", res.StatusCode, body)
	}
	if !strings.Contains(string(body), `"docker.io"`) || !strings.Contains(string(body), `"quay.io"`) || !strings.Contains(string(body), `"registry.access.redhat.com"`) {
		t.Fatalf("missing OCI upstreams: %s", body)
	}

	// 3. Populate maven and OCI mirrors via pull-through.
	for _, p := range []string{
		"/artifacts/maven/central/com/acme/lib/1.0.0/lib-1.0.0.jar",
		"/artifacts/maven/central/com/acme/lib/maven-metadata.xml",
		"/v2/hub/alpine/manifests/3.21",
		"/v2/hub/alpine/manifests/oldtag",
		"/v2/hub/alpine/blobs/" + layerDgst,
		"/v2/hub/alpine/blobs/" + cfgDgst,
	} {
		res, body := req(t, http.MethodGet, env.URL+p, agent, nil)
		if res.StatusCode != http.StatusOK {
			t.Fatalf("seed GET %s: %d %s", p, res.StatusCode, body)
		}
	}

	// 4. Packages listing for maven (metadata excluded) and oci.
	res, body = req(t, http.MethodGet, env.URL+"/artifacts/api/mirror/repositories/central/packages", admin, nil)
	if res.StatusCode != http.StatusOK || !strings.Contains(string(body), `"com.acme:lib"`) || strings.Contains(string(body), "maven-metadata.xml") {
		t.Fatalf("central packages: %d %s", res.StatusCode, body)
	}
	res, body = req(t, http.MethodGet, env.URL+"/artifacts/api/mirror/repositories/hub/packages", admin, nil)
	if res.StatusCode != http.StatusOK || !strings.Contains(string(body), `"library/alpine"`) || !strings.Contains(string(body), `"3.21"`) {
		t.Fatalf("hub packages: %d %s", res.StatusCode, body)
	}

	// 5. Cache entry eviction (roles, 409, metadata checksum alias, file delete, 404).
	res, _ = req(t, http.MethodDelete, env.URL+"/artifacts/api/mirror/repositories/central/entries?path=com/acme/lib/maven-metadata.xml.sha1", agent, nil)
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("agent on DELETE entry got %d, want 403", res.StatusCode)
	}
	res, _ = req(t, http.MethodDelete, env.URL+"/artifacts/api/mirror/repositories/hub/entries?path=x", admin, nil)
	if res.StatusCode != http.StatusConflict {
		t.Fatalf("non-maven repo DELETE entry got %d, want 409", res.StatusCode)
	}
	res, body = req(t, http.MethodDelete, env.URL+"/artifacts/api/mirror/repositories/central/entries?path=com/acme/lib/maven-metadata.xml.sha1", admin, nil)
	if res.StatusCode != http.StatusOK || !strings.Contains(string(body), `"kind":"metadata"`) {
		t.Fatalf("delete metadata via .sha1: %d %s", res.StatusCode, body)
	}
	res, body = req(t, http.MethodDelete, env.URL+"/artifacts/api/mirror/repositories/central/entries?path=/com/acme/lib/1.0.0/lib-1.0.0.jar", sys, nil)
	if res.StatusCode != http.StatusOK || !strings.Contains(string(body), `"kind":"file"`) {
		t.Fatalf("delete maven jar: %d %s", res.StatusCode, body)
	}
	res, _ = req(t, http.MethodDelete, env.URL+"/artifacts/api/mirror/repositories/central/entries?path=com/acme/lib/1.0.0/lib-1.0.0.jar", admin, nil)
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("second delete got %d, want 404", res.StatusCode)
	}

	// 6. Sweep RBAC, empty pins refusal, lock conflict, dry-run, grace window, and real eviction.
	res, _ = req(t, http.MethodPost, env.URL+"/artifacts/api/mirror/gc/sweep", admin, []byte(`{}`))
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("admin on sweep got %d, want 403", res.StatusCode)
	}
	res, _ = req(t, http.MethodPost, env.URL+"/artifacts/api/mirror/gc/sweep", sys, []byte(`{"pins":{"images":[]}}`))
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("empty pins.images got %d, want 400", res.StatusCode)
	}

	// Holding engine.SweepLock conflicts with 409.
	release, ok, err := app.Lock(context.Background(), env.Pool, engine.SweepLock)
	if err != nil || !ok {
		t.Fatalf("acquire SweepLock: %v %v", ok, err)
	}
	res, _ = req(t, http.MethodPost, env.URL+"/artifacts/api/mirror/gc/sweep", sys, []byte(`{"pins":{"images":[{"name":"alpine","version":"3.21"}]}}`))
	release()
	if res.StatusCode != http.StatusConflict {
		t.Fatalf("sweep while locked got %d, want 409", res.StatusCode)
	}

	// Within 7d grace period: unpinned oldtag is withheld, 3.21 is pinned.
	res, body = req(t, http.MethodPost, env.URL+"/artifacts/api/mirror/gc/sweep", sys,
		[]byte(`{"pins":{"images":[{"name":"alpine","version":"3.21"}]},"dryRun":false}`))
	if res.StatusCode != http.StatusOK {
		t.Fatalf("sweep within grace: %d %s", res.StatusCode, body)
	}
	if !strings.Contains(string(body), `"pinned":1`) || !strings.Contains(string(body), `"withheld":1`) {
		t.Fatalf("expected pinned=1 and withheld=1 inside grace period: %s", body)
	}

	// Age OCI tags/manifests past 7d grace period by updating DB timestamps back 10 days, then sweep via alias.
	_, err = env.Pool.Exec(context.Background(), `UPDATE oci_tag SET updated_at = updated_at - interval '10 days'`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = env.Pool.Exec(context.Background(), `UPDATE oci_manifest SET pushed_at = pushed_at - interval '10 days'`)
	if err != nil {
		t.Fatal(err)
	}
	res, body = req(t, http.MethodPost, env.URL+"/artifacts/api/mirror/gc/sweep", sys,
		[]byte(`{"pins":{"images":[{"name":"alpine","version":"3.21"}]}}`))
	if res.StatusCode != http.StatusOK {
		t.Fatalf("sweep past grace: %d %s", res.StatusCode, body)
	}
	if !strings.Contains(string(body), `"pinned":1`) || !strings.Contains(string(body), `"unpinned":1`) || !strings.Contains(string(body), `"deleted":1`) {
		t.Fatalf("expected pinned=1 unpinned=1 deleted=1: %s", body)
	}
}

func jsonInt(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}
