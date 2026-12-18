package oci

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/config"
)

func TestOciMirrorPullThroughBearerMountCollectionAndHostAlias(t *testing.T) {
	sharedLayer := randomBlob(t, 2048)
	cfgBlob := blobOf([]byte(`{"architecture":"amd64","os":"linux"}`))
	manifest := manifestOf(cfgBlob, sharedLayer)
	armCfg := blobOf([]byte(`{"architecture":"arm64","os":"linux"}`))
	armManifest := manifestOf(armCfg, sharedLayer)
	idx := blobOf([]byte(fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"manifests":[{"mediaType":%q,"digest":%q,"size":%d,"platform":{"architecture":"amd64","os":"linux"}},{"mediaType":%q,"digest":%q,"size":%d,"platform":{"architecture":"arm64","os":"linux"}}]}`,
		typeOCIIndex, typeOCIManifest, manifest.digest, len(manifest.raw), typeOCIManifest, armManifest.digest, len(armManifest.raw))))

	blobs := map[string]blob{
		sharedLayer.digest: sharedLayer,
		cfgBlob.digest:     cfgBlob,
	}
	manifests := map[string]struct {
		ct   string
		body []byte
	}{
		manifest.digest: {typeOCIManifest, manifest.raw},
		idx.digest:      {typeOCIIndex, idx.raw},
	}

	var tokenCalls, headCalls, getManifestCalls atomic.Int32
	var upstream *httptest.Server
	upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token":
			tokenCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":      "upstream-tok-1",
				"expires_in": 300,
			})
			return
		case strings.HasPrefix(r.URL.Path, "/v2/"):
			if r.Header.Get("Authorization") != "Bearer upstream-tok-1" {
				w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="registry.test",scope="repository:library/base:pull"`, upstream.URL))
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			switch {
			case r.URL.Path == "/v2/library/base/manifests/1":
				if r.Method == http.MethodHead {
					headCalls.Add(1)
					w.Header().Set("Content-Type", typeOCIManifest)
					w.Header().Set("Docker-Content-Digest", manifest.digest)
					w.Header().Set("Content-Length", fmt.Sprintf("%d", len(manifest.raw)))
					return
				}
				getManifestCalls.Add(1)
				w.Header().Set("Content-Type", typeOCIManifest)
				w.Header().Set("Docker-Content-Digest", manifest.digest)
				_, _ = w.Write(manifest.raw)
			case r.URL.Path == "/v2/library/multi/manifests/latest":
				w.Header().Set("Content-Type", typeOCIIndex)
				w.Header().Set("Docker-Content-Digest", idx.digest)
				_, _ = w.Write(idx.raw)
			case strings.HasPrefix(r.URL.Path, "/v2/library/base/manifests/sha256:"):
				dgst := strings.TrimPrefix(r.URL.Path, "/v2/library/base/manifests/")
				if m, ok := manifests[dgst]; ok {
					w.Header().Set("Content-Type", m.ct)
					w.Header().Set("Docker-Content-Digest", dgst)
					_, _ = w.Write(m.body)
					return
				}
				w.WriteHeader(http.StatusNotFound)
			case strings.HasPrefix(r.URL.Path, "/v2/library/base/blobs/"):
				dgst := strings.TrimPrefix(r.URL.Path, "/v2/library/base/blobs/")
				if b, ok := blobs[dgst]; ok {
					w.Header().Set("Content-Type", "application/octet-stream")
					w.Header().Set("Docker-Content-Digest", dgst)
					w.Header().Set("Content-Length", fmt.Sprintf("%d", len(b.raw)))
					if r.Method != http.MethodHead {
						_, _ = w.Write(b.raw)
					}
					return
				}
				w.WriteHeader(http.StatusNotFound)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(upstream.Close)

	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	env, g := start(t, func(c *config.Config) {
		c.Mirror.OCIEndpointOverride = upstream.URL
		c.Mirror.OCITagTTL = time.Hour
	})
	g.now = func() time.Time { return now }
	ci, reader := env.Idp.CIRun(t), env.Idp.Agent(t)

	// 1. Write refusal on oci-mirror even for qits:ci-run (AC #5).
	if code, body := putManifest(t, env.URL, "hub/library/base", "1", ci, manifest); code != http.StatusMethodNotAllowed {
		t.Fatalf("PUT to mirror got %d %s, want 405", code, body)
	}

	// 2. Pull via single-segment Docker Hub shortcut (hub/base -> hub/library/base) and Bearer challenge.
	res, body := do(t, http.MethodGet, env.URL+"/v2/hub/base/manifests/1", reader, nil)
	if res.StatusCode != http.StatusOK || string(body) != string(manifest.raw) {
		t.Fatalf("pull manifest: %d %s", res.StatusCode, body)
	}
	if res.Header.Get("Docker-Content-Digest") != manifest.digest {
		t.Fatalf("manifest digest header = %q, want %q", res.Header.Get("Docker-Content-Digest"), manifest.digest)
	}
	if tokenCalls.Load() != 1 || getManifestCalls.Load() != 1 {
		t.Fatalf("unexpected upstream calls: token=%d get=%d", tokenCalls.Load(), getManifestCalls.Load())
	}

	// Pull mirrored layer and config through the mirror.
	res, body = do(t, http.MethodGet, env.URL+"/v2/hub/library/base/blobs/"+sharedLayer.digest, reader, nil)
	if res.StatusCode != http.StatusOK || !bytes.Equal([]byte(body), sharedLayer.raw) {
		t.Fatalf("pull layer: %d len=%d", res.StatusCode, len(body))
	}
	res, _ = do(t, http.MethodGet, env.URL+"/v2/hub/base/blobs/"+cfgBlob.digest, reader, nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("pull config: %d", res.StatusCode)
	}

	// Within TTL: second GET serves locally with zero upstream hits.
	res, _ = do(t, http.MethodGet, env.URL+"/v2/hub/base/manifests/1", reader, nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("cached GET: %d", res.StatusCode)
	}
	if headCalls.Load() != 0 || getManifestCalls.Load() != 1 {
		t.Fatalf("expected cache hit within TTL, head=%d get=%d", headCalls.Load(), getManifestCalls.Load())
	}

	// Past TTL: revalidates with upstream HEAD only (no extra GET).
	now = now.Add(2 * time.Hour)
	res, _ = do(t, http.MethodGet, env.URL+"/v2/hub/base/manifests/1", reader, nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("revalidated GET: %d", res.StatusCode)
	}
	if headCalls.Load() != 1 || getManifestCalls.Load() != 1 {
		t.Fatalf("expected single HEAD revalidation without GET, head=%d get=%d", headCalls.Load(), getManifestCalls.Load())
	}

	// 3. Legacy mirror.* host resolves bare hub paths (/v2/base/manifests/1 and /v2/library/base/manifests/1).
	req, err := http.NewRequest(http.MethodGet, env.URL+"/v2/base/manifests/1", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "mirror.qits.local"
	req.Header.Set("Authorization", "Bearer "+reader)
	mRes, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	mBody, _ := io.ReadAll(mRes.Body)
	mRes.Body.Close()
	if mRes.StatusCode != http.StatusOK || string(mBody) != string(manifest.raw) {
		t.Fatalf("mirror host alias GET /v2/base/manifests/1: %d %s", mRes.StatusCode, mBody)
	}

	// 4. Lazy multi-arch index pull (child manifests not fetched yet) + Repair succeeds cleanly.
	res, body = do(t, http.MethodGet, env.URL+"/v2/hub/multi/manifests/latest", reader, nil)
	if res.StatusCode != http.StatusOK || string(body) != string(idx.raw) {
		t.Fatalf("lazy index pull: %d %s", res.StatusCode, body)
	}
	if r, err := g.Repair(t.Context()); err != nil || r.Changed() {
		t.Fatalf("repair with mirrored manifest & lazy index: %+v %v", r, err)
	}

	// 5. AC #3: Mirrored layer mounted into hosted qits/app is stored once on disk and survives mirror eviction.
	res, body = do(t, http.MethodPost, env.URL+"/v2/qits/app/blobs/uploads/?from=hub/library/base&mount="+sharedLayer.digest, ci, nil)
	if res.StatusCode != http.StatusCreated {
		t.Fatalf("cross-repo blob mount from mirror failed: %d %s", res.StatusCode, body)
	}
	uploadBlob(t, env.URL, "qits/app", ci, cfgBlob)
	appManifest := manifestOf(cfgBlob, sharedLayer)
	if code, body := putManifest(t, env.URL, "qits/app", "1", ci, appManifest); code != http.StatusCreated {
		t.Fatalf("push hosted app: %d %s", code, body)
	}
	blobFile := blobFileOf(env, sharedLayer.digest)
	if _, err := os.Stat(blobFile); err != nil {
		t.Fatalf("shared blob file missing: %v", err)
	}

	// Evict hub/library/base:1 from mirror.
	col, err := g.Collect(t.Context(), Collection{
		Tags:      []TagRef{{"hub", "library/base", "1"}},
		Manifests: []ManifestRef{{"hub", "library/base", manifest.digest}},
	})
	if err != nil {
		t.Fatalf("collect mirror manifest: %v", err)
	}
	if len(col.Tags) != 1 || len(col.Manifests) != 1 {
		t.Fatalf("unexpected collection result: %+v", col)
	}
	// Shared layer MUST still exist on disk and qits/app:1 MUST still serve it!
	if _, err := os.Stat(blobFile); err != nil {
		t.Fatalf("shared blob deleted during mirror eviction: %v", err)
	}
	res, body = do(t, http.MethodGet, env.URL+"/v2/qits/app/blobs/"+sharedLayer.digest, reader, nil)
	if res.StatusCode != http.StatusOK || !bytes.Equal([]byte(body), sharedLayer.raw) {
		t.Fatalf("hosted image pull after mirror eviction: %d len=%d", res.StatusCode, len(body))
	}
}
