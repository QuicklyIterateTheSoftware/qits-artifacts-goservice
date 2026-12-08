package oci

import (
	"bytes"
	"net/http"
	"os"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/config"
)

const digestOfNothing = "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

// uploadSessions counts the upload sessions an image has on the volume.
func uploadSessions(data, name string) int {
	entries, _ := os.ReadDir(data + "/oci/docker/registry/v2/repositories/" + name + "/_uploads")
	return len(entries)
}

// A POST with ?digest= and a body is the whole blob: 201, as in the Java
// service, and the blob is in the store.
func TestMonolithicUpload(t *testing.T) {
	env, _ := start(t, nil, nil)
	ci := env.Idp.CIRun(t)
	config, layer := blobOf([]byte(`{"architecture":"amd64","os":"linux"}`)), randomBlob(t, 64<<10)

	for _, b := range []blob{config, layer} {
		res, body := do(t, "POST", env.URL+"/v2/qits/app/blobs/uploads/?digest="+b.digest, ci, bytes.NewReader(b.raw), "Content-Type: application/octet-stream")
		if res.StatusCode != 201 || body != "" {
			t.Fatalf("monolithic upload: %d %s", res.StatusCode, body)
		}
		h := res.Header
		if h.Get("Location") != "/v2/qits/app/blobs/"+b.digest || h.Get("Docker-Content-Digest") != b.digest ||
			h.Get("Content-Length") != "0" || h.Get("Docker-Distribution-Api-Version") != "registry/2.0" {
			t.Fatalf("headers of a monolithic upload: %v", h)
		}
		if h.Get("Docker-Upload-Uuid") != "" {
			t.Fatalf("a monolithic upload answered with a session: %v", h)
		}
		res, body = do(t, "GET", env.URL+h.Get("Location"), ci, nil)
		if res.StatusCode != 200 || body != string(b.raw) {
			t.Fatalf("the blob after the upload: %d, %d bytes", res.StatusCode, len(body))
		}
	}
	if n := uploadSessions(env.Data, "qits/app"); n != 0 {
		t.Fatalf("%d upload sessions are left", n)
	}
	// The manifest that names both is accepted: the blobs are linked.
	m := manifestOf(config, layer)
	if s, body := putManifest(t, env.URL, "qits/app", "1", ci, m); s != 201 {
		t.Fatalf("manifest after monolithic uploads: %d %s", s, body)
	}
	// The same blob again is a success.
	if res, _ := do(t, "POST", env.URL+"/v2/qits/app/blobs/uploads/?digest="+layer.digest, ci, bytes.NewReader(layer.raw)); res.StatusCode != 201 {
		t.Fatalf("the same blob again: %d", res.StatusCode)
	}
	// A chunked body, and the "/uploads" spelling with no slash.
	other := randomBlob(t, 8<<10)
	req, _ := http.NewRequest("POST", env.URL+"/v2/qits/app/blobs/uploads?digest="+other.digest, bytes.NewReader(other.raw))
	req.ContentLength = -1
	req.Header.Set("Authorization", "Bearer "+ci)
	if res, body := env.Do(t, req); res.StatusCode != 201 || !exists(blobFileOf(env, other.digest)) {
		t.Fatalf("chunked monolithic upload: %d %s", res.StatusCode, body)
	}
	// No body: the digest of nothing is stored, as in the Java service.
	if res, body := do(t, "POST", env.URL+"/v2/qits/app/blobs/uploads/?digest="+digestOfNothing, ci, nil); res.StatusCode != 201 || res.Header.Get("Docker-Content-Digest") != digestOfNothing {
		t.Fatalf("the empty blob: %d %s", res.StatusCode, body)
	}
	// Without a digest the POST opens a session, as before.
	if res, _ := do(t, "POST", env.URL+"/v2/qits/app/blobs/uploads/", ci, nil); res.StatusCode != 202 || res.Header.Get("Docker-Upload-Uuid") == "" {
		t.Fatalf("a session start: %d %v", res.StatusCode, res.Header)
	}
}

// What a monolithic upload refuses, and that a refusal stores nothing.
func TestMonolithicUploadRefusals(t *testing.T) {
	env, _ := start(t, nil, func(c *config.Config) { c.Limits.OCILayer = 64 << 10 })
	ci := env.Idp.CIRun(t)
	b, claimed := randomBlob(t, 4096), randomBlob(t, 16)
	nothingStored := func(what string) {
		t.Helper()
		if exists(env.Data + "/oci/docker/registry/v2/blobs") {
			t.Fatalf("%s left a blob", what)
		}
		if n := uploadSessions(env.Data, "qits/app"); n != 0 {
			t.Fatalf("%s left %d upload sessions", what, n)
		}
		tmp, _ := os.ReadDir(env.Data + "/.tmp")
		if len(tmp) != 0 {
			t.Fatalf("%s left %d temp files", what, len(tmp))
		}
	}

	// The body does not hash to the digest.
	res, body := do(t, "POST", env.URL+"/v2/qits/app/blobs/uploads/?digest="+claimed.digest, ci, bytes.NewReader(b.raw))
	if res.StatusCode != 400 || !strings.Contains(body, `"code":"DIGEST_INVALID"`) ||
		!strings.Contains(body, `"message":"uploaded content does not match the claimed digest"`) ||
		!strings.Contains(body, `"expected":"`+claimed.digest+`"`) || !strings.Contains(body, `"actual":"`+b.digest+`"`) {
		t.Fatalf("digest mismatch: %d %s", res.StatusCode, body)
	}
	if res.Header.Get("Location") != "" || res.Header.Get("Docker-Content-Digest") != "" {
		t.Fatalf("a refusal named a blob: %v", res.Header)
	}
	nothingStored("a digest mismatch")
	// No body, and a digest of something.
	res, body = do(t, "POST", env.URL+"/v2/qits/app/blobs/uploads/?digest="+claimed.digest, ci, nil)
	if res.StatusCode != 400 || !strings.Contains(body, `"actual":"`+digestOfNothing+`"`) {
		t.Fatalf("no body: %d %s", res.StatusCode, body)
	}
	nothingStored("an upload with no body")

	// Not a sha256 digest.
	for _, bad := range []string{"", "nonsense", "sha256:abc", "sha512:" + strings.Repeat("a", 128), "sha256:" + strings.Repeat("A", 64)} {
		res, body = do(t, "POST", env.URL+"/v2/qits/app/blobs/uploads/?digest="+bad, ci, bytes.NewReader(b.raw))
		if res.StatusCode != 400 || !strings.Contains(body, `"code":"DIGEST_INVALID"`) ||
			!strings.Contains(body, `"message":"digest is not a well-formed sha256 digest"`) || !strings.Contains(body, `"detail":{"digest":"`+bad+`"}`) {
			t.Fatalf("digest %q: %d %s", bad, res.StatusCode, body)
		}
	}
	nothingStored("a bad digest")

	// Over the layer cap: with a declared length, and chunked.
	big := randomBlob(t, 100<<10)
	for _, chunked := range []bool{false, true} {
		req, _ := http.NewRequest("POST", env.URL+"/v2/qits/app/blobs/uploads/?digest="+big.digest, bytes.NewReader(big.raw))
		if chunked {
			req.ContentLength = -1
		}
		req.Header.Set("Authorization", "Bearer "+ci)
		res, body := env.Do(t, req)
		if res.StatusCode != 413 || !strings.Contains(body, `"code":"SIZE_INVALID"`) || !strings.Contains(body, "Upload exceeds the repository type's size cap of 65536 bytes") {
			t.Fatalf("over the cap (chunked=%v): %d %s", chunked, res.StatusCode, body)
		}
		nothingStored("an upload over the cap")
	}
	// A repository that is not there.
	if res, body = do(t, "POST", env.URL+"/v2/nothing/app/blobs/uploads/?digest="+b.digest, ci, bytes.NewReader(b.raw)); res.StatusCode != 404 || !strings.Contains(body, "NAME_UNKNOWN") {
		t.Fatalf("unknown repository: %d %s", res.StatusCode, body)
	}

	// Only a CI run publishes: the guard refuses everyone else before the
	// route, and no credential at all is a 401.
	for name, token := range map[string]string{"agent": env.Idp.Agent(t), "admin": env.Idp.Admin(t), "system": env.Idp.System(t)} {
		res, body = do(t, "POST", env.URL+"/v2/qits/app/blobs/uploads/?digest="+b.digest, token, bytes.NewReader(b.raw))
		if res.StatusCode != 403 || !strings.Contains(body, `"code":"DENIED"`) {
			t.Fatalf("%s: %d %s", name, res.StatusCode, body)
		}
	}
	if res, _ = do(t, "POST", env.URL+"/v2/qits/app/blobs/uploads/?digest="+b.digest, "", bytes.NewReader(b.raw)); res.StatusCode != 401 {
		t.Fatalf("no credential: %d", res.StatusCode)
	}
	nothingStored("a refused caller")
	// Under the cap it goes.
	if res, body = do(t, "POST", env.URL+"/v2/qits/app/blobs/uploads/?digest="+b.digest, ci, bytes.NewReader(b.raw)); res.StatusCode != 201 {
		t.Fatalf("under the cap: %d %s", res.StatusCode, body)
	}
}
