package oci

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/ingress"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/server"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/health"
)

// second starts another instance of the service on env's volume and
// database, behind its own gate: the other process of a start-first
// deploy, or the new process after a restart. It shares nothing in memory
// with the first: its own view of the volume, its own Registry.
func second(t testing.TB, env *testkit.Env) (url string, g *Registry) {
	t.Helper()
	handler, g := instance(t, env, env.Data)
	if g == mustFor(t, env) {
		t.Fatal("the second instance got the first one's registry")
	}
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv.URL, g
}

// instance is the whole service, gate included, on the volume at dataDir,
// with env's database, idp and upstream.
func instance(t testing.TB, env *testkit.Env, dataDir string) (http.Handler, *Registry) {
	t.Helper()
	volume, err := blobfs.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	d := &app.Deps{
		Config: env.Deps.Config, DB: env.Pool, Volume: volume,
		Files: &files.Files{Volume: volume, DB: env.Pool}, Upstream: env.Deps.Upstream,
		Auth: env.Deps.Auth, Guard: &ingress.PublishGuard{Validator: env.Deps.Auth, Log: log}, Log: log,
	}
	d.Config.DataDir = dataDir
	g, err := For(d)
	if err != nil {
		t.Fatal(err)
	}
	own := &auth.ClientCredentials{TokenURL: env.Idp.URL + "/token", ClientID: testkit.OwnClientID, ClientSecret: testkit.OwnClientSecret}
	var probes health.Registry
	handler := ingress.Wrap(server.New(d, &probes, []app.Family{repositories.Family(), Family()}), ingress.Options{
		Gate:     &auth.Normalizer{Validator: env.Deps.Auth, Client: own, IdpURL: env.Idp.URL, Domain: d.Config.Domain, Log: log},
		Sessions: &auth.SessionGate{Client: own, IdpURL: env.Idp.URL, Domain: d.Config.Domain, Log: log},
		CORS:     d.Config.Ingress.CORS,
		Domain:   d.Config.Domain,
	})
	return handler, g
}

func mustFor(t testing.TB, env *testkit.Env) *Registry {
	t.Helper()
	g, err := For(env.Deps)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// blob is some bytes with their digest.
type blob struct {
	raw    []byte
	digest string
}

func blobOf(raw []byte) blob {
	sum := sha256.Sum256(raw)
	return blob{raw, "sha256:" + hex.EncodeToString(sum[:])}
}

func randomBlob(t testing.TB, size int) blob {
	t.Helper()
	raw := make([]byte, size)
	f, err := os.Open("/dev/urandom")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := io.ReadFull(f, raw); err != nil {
		t.Fatal(err)
	}
	return blobOf(raw)
}

// startUpload opens an upload session and returns its Location.
func startUpload(t testing.TB, base, name, token string) string {
	t.Helper()
	res, body := do(t, "POST", base+"/v2/"+name+"/blobs/uploads/", token, nil)
	if res.StatusCode != 202 {
		t.Fatalf("start upload: %d %s", res.StatusCode, body)
	}
	return res.Header.Get("Location")
}

// uploadBlob sends a blob as a client does: POST, one PATCH, PUT.
func uploadBlob(t testing.TB, base, name, token string, b blob) {
	t.Helper()
	location := startUpload(t, base, name, token)
	res, body := do(t, "PATCH", base+location, token, bytes.NewReader(b.raw), "Content-Type: application/octet-stream")
	if res.StatusCode != 202 {
		t.Fatalf("PATCH: %d %s", res.StatusCode, body)
	}
	res, body = do(t, "PUT", base+res.Header.Get("Location")+"&digest="+b.digest, token, nil)
	if res.StatusCode != 201 {
		t.Fatalf("PUT blob: %d %s", res.StatusCode, body)
	}
}

// manifestOf is an OCI image manifest that names the config and the layers.
func manifestOf(config blob, layers ...blob) blob {
	var ls []string
	for _, l := range layers {
		ls = append(ls, fmt.Sprintf(`{"mediaType":"application/vnd.oci.image.layer.v1.tar+gzip","digest":%q,"size":%d}`, l.digest, len(l.raw)))
	}
	return blobOf([]byte(fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":%q,"size":%d},"layers":[%s]}`,
		typeOCIManifest, config.digest, len(config.raw), strings.Join(ls, ","))))
}

// putManifest PUTs a manifest and returns the status and the body.
func putManifest(t testing.TB, base, name, ref, token string, m blob) (int, string) {
	t.Helper()
	res, body := do(t, "PUT", base+"/v2/"+name+"/manifests/"+ref, token, bytes.NewReader(m.raw), "Content-Type: "+typeOCIManifest)
	return res.StatusCode, body
}

// age makes a file look older than it is.
func age(t testing.TB, path string, by time.Duration) {
	t.Helper()
	old := time.Now().Add(-by)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
}

func blobFileOf(env *testkit.Env, digest string) string {
	hexa := strings.TrimPrefix(digest, "sha256:")
	return env.Data + "/oci/docker/registry/v2/blobs/sha256/" + hexa[:2] + "/" + hexa + "/data"
}

func status(t testing.TB, method, url, token string) int {
	t.Helper()
	res, _ := do(t, method, url, token, nil)
	return res.StatusCode
}

// eventually waits up to five seconds for what to hold.
func eventually(t testing.TB, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("never true: %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
