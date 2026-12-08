package oci

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/crane"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/config"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

// A CI run pushes and anyone with a credential pulls, through the whole
// gate. The rows say who pushed.
func TestPushAndPull(t *testing.T) {
	env, g := start(t, nil, nil)
	host := hostOf(env.URL)
	ci, agent := env.Idp.CIRun(t), env.Idp.Agent(t)

	l1, l2 := layer(t, 4096), layer(t, 8192)
	img := image(t, l1, l2)
	mustPush(t, img, host+"/qits/build-images/ci-base:2026.1.0", as(ci))
	if !exists(blobPath(env.Data, digestOf(t, l1))) {
		t.Fatal("the layer is not a file under <volume>/oci")
	}

	dgst := digestOf(t, img).String()
	m, ok := manifestRow(t, env, "build-images/ci-base", dgst)
	if !ok {
		t.Fatal("no manifest row")
	}
	if m.PublishedBy == nil || *m.PublishedBy != "ci-run-1" || m.Source != SourcePublish || m.MediaType != typeOCIManifest && m.MediaType != typeDockerManifest {
		t.Fatalf("manifest row: %+v", m)
	}
	raw, _ := img.RawManifest()
	cfgSize, _ := img.RawConfigFile()
	s1, _ := l1.Size()
	s2, _ := l2.Size()
	if want := int64(len(raw)+len(cfgSize)) + s1 + s2; m.SizeBytes != int64(len(raw)) || m.ImageBytes != want {
		t.Fatalf("sizes: document %d, image %d, want %d and %d", m.SizeBytes, m.ImageBytes, len(raw), want)
	}
	tag, ok := tagRow(t, env, "build-images/ci-base", "2026.1.0")
	if !ok || tag.Digest != dgst || tag.PublishedBy == nil || *tag.PublishedBy != "ci-run-1" {
		t.Fatalf("tag row: %+v", tag)
	}

	// A read moves accessed_at of the manifest and of the tag.
	if m.AccessedAt.Valid || tag.AccessedAt.Valid {
		t.Fatal("the rows were read before the pull")
	}
	mustPullAll(t, host+"/qits/build-images/ci-base:2026.1.0", as(agent))
	m, _ = manifestRow(t, env, "build-images/ci-base", dgst)
	tag, _ = tagRow(t, env, "build-images/ci-base", "2026.1.0")
	if !m.AccessedAt.Valid || !tag.AccessedAt.Valid {
		t.Fatalf("accessed_at did not move: %v %v", m.AccessedAt, tag.AccessedAt)
	}

	// The explorer's reads.
	images, err := g.Images(t.Context(), "qits")
	if err != nil || len(images) != 1 || images[0].Name != "build-images/ci-base" || images[0].TagCount != 1 || images[0].ManifestCount != 1 || images[0].SizeBytes != m.ImageBytes {
		t.Fatalf("images: %+v %v", images, err)
	}
	tags, err := g.Tags(t.Context(), "qits", "build-images/ci-base")
	if err != nil || len(tags) != 1 || tags[0].SizeBytes != m.ImageBytes || tags[0].Digest != dgst {
		t.Fatalf("tags: %+v %v", tags, err)
	}
	manifests, err := g.Manifests(t.Context(), "qits", "build-images/ci-base")
	if err != nil || len(manifests) != 1 || len(manifests[0].Tags) != 1 || len(manifests[0].Blobs) != 4 {
		t.Fatalf("manifests: %+v %v", manifests, err)
	}
	items, size, err := g.Usage(t.Context(), "qits")
	if err != nil || items != 1 || size != m.ImageBytes {
		t.Fatalf("usage: %d %d %v", items, size, err)
	}
}

// docker's flow: the 401 names /token, the client trades a Basic credential
// there for a bearer, and pushes with it.
func TestLoginFlow(t *testing.T) {
	env, _ := start(t, nil, nil)
	env.Idp.GrantRoles = []string{testkit.RoleCIRun}
	host := hostOf(env.URL)

	res, _ := do(t, "GET", env.URL+"/v2/", "", nil)
	if res.StatusCode != 401 || !strings.Contains(strings.Join(res.Header.Values("WWW-Authenticate"), "\n"), `Bearer realm="`+env.URL+`/token"`) {
		t.Fatalf("no challenge: %d %q", res.StatusCode, res.Header.Values("WWW-Authenticate"))
	}
	res, body := do(t, "GET", env.URL+"/v2/", env.Idp.Agent(t), nil)
	if res.StatusCode != 200 || strings.TrimSpace(body) != "{}" || res.Header.Get("Docker-Distribution-Api-Version") != "registry/2.0" {
		t.Fatalf("version check: %d %q %v", res.StatusCode, body, res.Header)
	}
	res, body = do(t, "GET", env.URL+"/v2", env.Idp.Agent(t), nil)
	if res.StatusCode != 200 || strings.TrimSpace(body) != "{}" {
		t.Fatalf("/v2 without the slash: %d %q", res.StatusCode, body)
	}

	// A CI run logs in as token:qits_tok_...
	login := crane.WithAuth(&authn.Basic{Username: "token", Password: testkit.LiveToken})
	img := image(t, layer(t, 2048))
	mustPush(t, img, host+"/qits/app:1", login)
	mustPullAll(t, host+"/qits/app:1", login)
	// A client id and secret work too.
	mustPullAll(t, host+"/qits/app:1", crane.WithAuth(&authn.Basic{Username: testkit.GrantClientID, Password: testkit.GrantClientSecret}))
	if err := crane.Push(img, host+"/qits/app:2", crane.WithAuth(&authn.Basic{Username: "token", Password: "qits_tok_unknown"})); err == nil {
		t.Fatal("a push with an unknown token went through")
	}
}

// Only qits:ci-run pushes. Everyone else is refused before anything is stored.
func TestOnlyACIRunPushes(t *testing.T) {
	env, _ := start(t, nil, nil)
	host := hostOf(env.URL)
	img := image(t, layer(t, 1024))
	for name, token := range map[string]string{"agent": env.Idp.Agent(t), "admin": env.Idp.Admin(t), "system": env.Idp.System(t)} {
		err := crane.Push(img, host+"/qits/app:1", as(token))
		if err == nil || !strings.Contains(err.Error(), "DENIED") {
			t.Errorf("%s pushed: %v", name, err)
		}
	}
	res, body := do(t, "POST", env.URL+"/v2/qits/app/blobs/uploads/", env.Idp.Agent(t), nil)
	if res.StatusCode != 403 || !strings.Contains(body, `"code":"DENIED"`) || !res.Close {
		t.Fatalf("refusal: %d %s", res.StatusCode, body)
	}
	if exists(env.Data + "/oci/docker") {
		t.Fatal("a refused push left files")
	}
	// A pull needs any valid credential, and gets nothing without one.
	if _, err := crane.Manifest(host + "/qits/app:1"); err == nil || !strings.Contains(err.Error(), "401") && !strings.Contains(err.Error(), "UNAUTHORIZED") {
		t.Fatalf("a pull with no credential: %v", err)
	}
}

// A tag may move. The old manifest stays reachable by digest.
func TestATagMoves(t *testing.T) {
	env, _ := start(t, nil, nil)
	host, ci := hostOf(env.URL), env.Idp.CIRun(t)
	first, second := image(t, layer(t, 512)), image(t, layer(t, 512))
	mustPush(t, first, host+"/qits/app:main", as(ci))
	before, _ := tagRow(t, env, "app", "main")
	mustPush(t, second, host+"/qits/app:main", as(ci))
	got, err := crane.Digest(host+"/qits/app:main", as(ci))
	if err != nil || got != digestOf(t, second).String() {
		t.Fatalf("the tag did not move: %s %v", got, err)
	}
	mustPullAll(t, host+"/qits/app@"+digestOf(t, first).String(), as(ci))
	after, _ := tagRow(t, env, "app", "main")
	if after.Digest != digestOf(t, second).String() || !after.UpdatedAt.Time.After(before.UpdatedAt.Time) {
		t.Fatalf("tag row: %+v, before %+v", after, before)
	}
	if _, ok := manifestRow(t, env, "app", digestOf(t, first).String()); !ok {
		t.Fatal("the old manifest lost its row")
	}
}

// An index (buildkit pushes one per build): children by digest, then the
// index by tag. The footprint of the index is the union of its children.
func TestIndex(t *testing.T) {
	env, g := start(t, nil, nil)
	host, ci := hostOf(env.URL), env.Idp.CIRun(t)
	shared := layer(t, 2048)
	amd, arm := image(t, shared, layer(t, 1024)), image(t, shared, layer(t, 1024))
	idx := indexOf(t, amd, arm)
	if err := pushIndex(idx, host+"/qits/multi:1", ci); err != nil {
		t.Fatal(err)
	}
	manifests, err := g.Manifests(t.Context(), "qits", "multi")
	if err != nil || len(manifests) != 3 {
		t.Fatalf("manifests: %d %v", len(manifests), err)
	}
	tags, _ := g.Tags(t.Context(), "qits", "multi")
	images, _ := g.Images(t.Context(), "qits")
	// The index reaches itself, two manifests, two configs, three layers.
	var index Manifest
	for _, m := range manifests {
		if m.MediaType == typeOCIIndex {
			index = m
		}
	}
	if len(index.Blobs) != 8 || tags[0].SizeBytes != index.SizeBytes || images[0].SizeBytes != index.SizeBytes {
		t.Fatalf("footprint: %d blobs, tag %d, image %d, index %d", len(index.Blobs), tags[0].SizeBytes, images[0].SizeBytes, index.SizeBytes)
	}
}

// Where this registry answers as the Java service did, and not as
// distribution alone would.
func TestAdapters(t *testing.T) {
	env, _ := start(t, nil, nil)
	host, ci, agent := hostOf(env.URL), env.Idp.CIRun(t), env.Idp.Agent(t)
	img := image(t, layer(t, 1024))
	mustPush(t, img, host+"/qits/contract-image:2100.1.0", as(ci))
	dgst := digestOf(t, img).String()

	t.Run("no deletion on the wire", func(t *testing.T) {
		for _, path := range []string{"/v2/qits/contract-image/manifests/2100.1.0", "/v2/qits/contract-image/manifests/" + dgst,
			"/v2/qits/contract-image/blobs/" + dgst, "/v2/qits/contract-image/blobs/uploads/x", "/v2/nothing"} {
			for _, token := range []string{ci, agent, env.Idp.Admin(t)} {
				res, body := do(t, "DELETE", env.URL+path, token, nil)
				if res.StatusCode != 405 || body != `{"errors":[{"code":"UNSUPPORTED","message":"this registry does not implement deletion"}]}` {
					t.Fatalf("DELETE %s: %d %s", path, res.StatusCode, body)
				}
			}
		}
		mustPullAll(t, host+"/qits/contract-image:2100.1.0", as(agent))
	})
	t.Run("no catalog, no referrers, no route", func(t *testing.T) {
		for _, path := range []string{"/v2/_catalog", "/v2/qits/contract-image/referrers/" + dgst, "/v2/qits/app/manifests/bad!tag"} {
			res, body := do(t, "GET", env.URL+path, agent, nil)
			if res.StatusCode != 404 || !strings.Contains(body, `"code":"UNSUPPORTED","message":"not a route this registry serves"`) {
				t.Fatalf("GET %s: %d %s", path, res.StatusCode, body)
			}
		}
		for _, path := range []string{"/artifacts/v2/", "/artifacts/api/v2/"} {
			if res, _ := do(t, "GET", env.URL+path, agent, nil); res.StatusCode != 404 {
				t.Fatalf("GET %s: %d", path, res.StatusCode)
			}
		}
	})
	t.Run("names", func(t *testing.T) {
		res, body := do(t, "GET", env.URL+"/v2/alpine/manifests/latest", agent, nil)
		if res.StatusCode != 400 || !strings.Contains(body, `"code":"NAME_INVALID"`) {
			t.Fatalf("one part: %d %s", res.StatusCode, body)
		}
		// A repository of another type, and one that does not exist.
		for _, name := range []string{"npm/app", "nothing/app"} {
			res, body = do(t, "GET", env.URL+"/v2/"+name+"/tags/list", agent, nil)
			if res.StatusCode != 404 || !strings.Contains(body, `"code":"NAME_UNKNOWN"`) || !strings.Contains(body, `"detail":{"name":"`+name+`"}`) {
				t.Fatalf("%s: %d %s", name, res.StatusCode, body)
			}
		}
		// A push never makes a repository.
		err := crane.Push(img, host+"/nothing/app:1", as(ci))
		if err == nil || !strings.Contains(err.Error(), "NAME_UNKNOWN") {
			t.Fatalf("a push made a repository: %v", err)
		}
	})
	t.Run("Accept is not needed on a manifest read", func(t *testing.T) {
		// qits-ci and qits-bootstrap send none; distribution alone answers
		// 404 for an OCI manifest then.
		for _, method := range []string{"GET", "HEAD"} {
			res, body := do(t, method, env.URL+"/v2/qits/contract-image/manifests/2100.1.0", agent, nil)
			if res.StatusCode != 200 || res.Header.Get("Docker-Content-Digest") != dgst || res.Header.Get("Content-Type") != typeOCIManifest {
				t.Fatalf("%s: %d %v %s", method, res.StatusCode, res.Header, body)
			}
			raw, _ := img.RawManifest()
			if method == "GET" && body != string(raw) {
				t.Fatal("the manifest bytes changed")
			}
			if res.Header.Get("Content-Length") != fmt.Sprint(len(raw)) {
				t.Fatalf("Content-Length %q", res.Header.Get("Content-Length"))
			}
		}
		res, _ := do(t, "GET", env.URL+"/v2/qits/contract-image/manifests/2100.1.0", agent, nil, "Accept: application/json")
		if res.StatusCode != 200 {
			t.Fatalf("with another Accept: %d", res.StatusCode)
		}
	})
	t.Run("tags", func(t *testing.T) {
		// The golden masters of the Java service, byte for byte but the newline.
		res, body := do(t, "GET", env.URL+"/v2/qits/contract-image/tags/list?n=1000", agent, nil)
		if res.StatusCode != 200 || strings.TrimSpace(body) != `{"name":"qits/contract-image","tags":["2100.1.0"]}` || !strings.HasPrefix(res.Header.Get("Content-Type"), "application/json") {
			t.Fatalf("%d %s", res.StatusCode, body)
		}
		res, body = do(t, "GET", env.URL+"/v2/qits/contract-absent-image/tags/list?n=1000", agent, nil)
		if res.StatusCode != 200 || strings.TrimSpace(body) != `{"name":"qits/contract-absent-image","tags":[]}` {
			t.Fatalf("an image nobody pushed: %d %s", res.StatusCode, body)
		}
		for _, tag := range []string{"a", "b", "c"} {
			if err := crane.Tag(host+"/qits/contract-image:2100.1.0", tag, as(ci)); err != nil {
				t.Fatal(err)
			}
		}
		res, body = do(t, "GET", env.URL+"/v2/qits/contract-image/tags/list?n=2", agent, nil)
		if strings.TrimSpace(body) != `{"name":"qits/contract-image","tags":["2100.1.0","a"]}` || res.Header.Get("Link") != `</v2/qits/contract-image/tags/list?last=a&n=2>; rel="next"` {
			t.Fatalf("page 1: %s, Link %q", body, res.Header.Get("Link"))
		}
		res, body = do(t, "GET", env.URL+"/v2/qits/contract-image/tags/list?last=a&n=2", agent, nil)
		if strings.TrimSpace(body) != `{"name":"qits/contract-image","tags":["b","c"]}` || res.Header.Get("Link") != "" {
			t.Fatalf("page 2: %s, Link %q", body, res.Header.Get("Link"))
		}
		if res, _ = do(t, "GET", env.URL+"/v2/qits/contract-image/tags/list?n=x", agent, nil); res.StatusCode != 400 {
			t.Fatalf("n=x: %d", res.StatusCode)
		}
		got, err := crane.ListTags(host+"/qits/contract-image", as(agent))
		if err != nil || len(got) != 4 {
			t.Fatalf("crane ls: %v %v", got, err)
		}
	})
	t.Run("absent", func(t *testing.T) {
		for _, method := range []string{"GET", "HEAD"} {
			res, body := do(t, method, env.URL+"/v2/qits/contract-absent-image/manifests/2100.1.0", env.Idp.System(t), nil)
			if res.StatusCode != 404 || method == "GET" && !strings.Contains(body, "MANIFEST_UNKNOWN") {
				t.Fatalf("%s: %d %s", method, res.StatusCode, body)
			}
		}
		res, body := do(t, "GET", env.URL+"/v2/qits/contract-image/blobs/sha256:"+strings.Repeat("a", 64), agent, nil)
		if res.StatusCode != 404 || !strings.Contains(body, "BLOB_UNKNOWN") {
			t.Fatalf("blob: %d %s", res.StatusCode, body)
		}
	})
	t.Run("blob headers", func(t *testing.T) {
		l, _ := img.Layers()
		h := digestOf(t, l[0])
		size, _ := l[0].Size()
		res, _ := do(t, "HEAD", env.URL+"/v2/qits/contract-image/blobs/"+h.String(), agent, nil)
		if res.StatusCode != 200 || res.Header.Get("Content-Length") != fmt.Sprint(size) || res.Header.Get("Docker-Content-Digest") != h.String() ||
			res.Header.Get("Content-Type") != "application/octet-stream" || res.Header.Get("Etag") != `"`+h.String()+`"` {
			t.Fatalf("HEAD blob: %d %v", res.StatusCode, res.Header)
		}
		res, body := do(t, "GET", env.URL+"/v2/qits/contract-image/blobs/"+h.String(), agent, nil, "Range: bytes=10-19")
		if res.StatusCode != 206 || len(body) != 10 {
			t.Fatalf("Range: %d, %d bytes", res.StatusCode, len(body))
		}
	})
}

// The caps of the Java service: 4M per manifest, 1G per layer (smaller
// here). The refusal is the registry's envelope, and nothing is stored.
func TestCaps(t *testing.T) {
	env, _ := start(t, nil, func(c *config.Config) {
		c.Limits.OCIManifest = 2048
		c.Limits.OCILayer = 64 << 10
	})
	host, ci := hostOf(env.URL), env.Idp.CIRun(t)

	big := `{"schemaVersion":2,"mediaType":"` + typeOCIManifest + `","annotations":{"pad":"` + strings.Repeat("x", 4096) + `"}}`
	for _, chunked := range []bool{false, true} {
		var body = strings.NewReader(big)
		req, _ := http.NewRequest("PUT", env.URL+"/v2/qits/app/manifests/1", body)
		if chunked {
			req.ContentLength = -1
		}
		req.Header.Set("Authorization", "Bearer "+ci)
		req.Header.Set("Content-Type", typeOCIManifest)
		res, out := env.Do(t, req)
		if res.StatusCode != 413 || !strings.Contains(out, `"code":"SIZE_INVALID"`) {
			t.Fatalf("manifest over the cap (chunked=%v): %d %s", chunked, res.StatusCode, out)
		}
	}

	// A layer over the cap, as crane sends it: a chunked PATCH.
	err := crane.Push(image(t, layer(t, 256<<10)), host+"/qits/app:1", as(ci))
	if err == nil || !strings.Contains(err.Error(), "SIZE_INVALID") && !strings.Contains(err.Error(), "413") {
		t.Fatalf("a layer over the cap went through: %v", err)
	}
	// With a declared length: refused before a byte is read.
	res, _ := do(t, "POST", env.URL+"/v2/qits/app/blobs/uploads/", ci, nil)
	location := res.Header.Get("Location")
	if res.StatusCode != 202 || !strings.HasPrefix(location, "/v2/qits/app/blobs/uploads/") {
		t.Fatalf("start: %d %q", res.StatusCode, location)
	}
	res, out := do(t, "PATCH", env.URL+location, ci, bytes.NewReader(make([]byte, 100<<10)), "Content-Type: application/octet-stream")
	if res.StatusCode != 413 || !strings.Contains(out, "Upload exceeds the repository type's size cap of 65536 bytes") {
		t.Fatalf("PATCH over the cap: %d %s", res.StatusCode, out)
	}
	// The session is dropped, as in the Java service.
	if res, out = do(t, "PATCH", env.URL+location, ci, strings.NewReader("x"), "Content-Type: application/octet-stream"); res.StatusCode != 404 {
		t.Fatalf("the session lived on: %d %s", res.StatusCode, out)
	}
	// The cap is per session, not per request: two chunks that pass it together.
	res, _ = do(t, "POST", env.URL+"/v2/qits/app/blobs/uploads/", ci, nil)
	res, out = do(t, "PATCH", env.URL+res.Header.Get("Location"), ci, bytes.NewReader(make([]byte, 40<<10)), "Content-Type: application/octet-stream")
	if res.StatusCode != 202 {
		t.Fatalf("first chunk: %d %s", res.StatusCode, out)
	}
	res, out = do(t, "PATCH", env.URL+res.Header.Get("Location"), ci, bytes.NewReader(make([]byte, 40<<10)), "Content-Type: application/octet-stream")
	if res.StatusCode != 413 {
		t.Fatalf("second chunk: %d %s", res.StatusCode, out)
	}
	// A layer under the cap still goes.
	mustPush(t, image(t, layer(t, 8<<10)), host+"/qits/app:1", as(ci))
}

// A cross-repository mount: the source must be an image of an OCI
// repository. A miss is a plain session start, never an error.
func TestMount(t *testing.T) {
	env, _ := start(t, nil, nil)
	host, ci := hostOf(env.URL), env.Idp.CIRun(t)
	l := layer(t, 4096)
	mustPush(t, image(t, l), host+"/qits/base:1", as(ci))
	h := digestOf(t, l).String()

	res, _ := do(t, "POST", env.URL+"/v2/qits/app/blobs/uploads/?mount="+h+"&from=qits/base", ci, nil)
	if res.StatusCode != 201 || res.Header.Get("Location") != "/v2/qits/app/blobs/"+h {
		t.Fatalf("mount: %d %q", res.StatusCode, res.Header.Get("Location"))
	}
	for _, from := range []string{"npm/base", "nothing/base", "base", "qits/other"} {
		res, _ = do(t, "POST", env.URL+"/v2/qits/app2/blobs/uploads/?mount="+h+"&from="+from, ci, nil)
		if res.StatusCode != 202 {
			t.Fatalf("mount from %s: %d", from, res.StatusCode)
		}
	}
	// crane mounts by itself when it copies inside one registry.
	if err := crane.Copy(host+"/qits/base:1", host+"/qits/copy:1", as(ci)); err != nil {
		t.Fatal(err)
	}
	mustPullAll(t, host+"/qits/copy:1", as(ci))
}

// The rows of an image as JSON, for a failure message.
func dump(v any) string { b, _ := json.Marshal(v); return string(b) }

// Every /v2 route of the Java service (13.4) is served, and the publish
// guard stands before the writing ones. (These lines were in the route
// table of internal/server while this family was a stub.)
func TestEveryRouteIsServed(t *testing.T) {
	env, _ := start(t, nil, nil)
	agent, ci := env.Idp.Agent(t), env.Idp.CIRun(t)
	blob := "sha256:" + strings.Repeat("a", 64)
	for _, c := range []struct {
		method, path, bearer string
		want                 int
	}{
		{"GET", "/v2", agent, 200}, {"GET", "/v2/", agent, 200}, {"GET", "/v2/", "", 401},
		{"GET", "/v2/qits/app/blobs/" + blob, agent, 404}, {"HEAD", "/v2/qits/app/blobs/" + blob, agent, 404},
		{"GET", "/v2/qits/app/blobs/uploads/session-1", agent, 404},
		{"GET", "/v2/qits/app/manifests/latest", agent, 404}, {"HEAD", "/v2/qits/app/manifests/latest", agent, 404},
		{"GET", "/v2/qits/app/manifests/latest", "", 401},
		{"GET", "/v2/qits/app/tags/list", agent, 200},
		{"DELETE", "/v2/qits/app/manifests/latest", agent, 405}, {"GET", "/v2/_catalog", agent, 404},
		{"POST", "/v2/qits/app/blobs/uploads/", agent, 403}, {"PATCH", "/v2/qits/app/blobs/uploads/session-1", agent, 403},
		{"PUT", "/v2/qits/app/blobs/uploads/session-1?digest=" + blob, agent, 403}, {"PUT", "/v2/qits/app/manifests/latest", agent, 403},
		{"POST", "/v2/qits/app/blobs/uploads/", "", 401},
		{"POST", "/v2/qits/app/blobs/uploads/", ci, 202}, {"PATCH", "/v2/qits/app/blobs/uploads/session-1", ci, 404},
		{"PUT", "/v2/qits/app/blobs/uploads/session-1?digest=" + blob, ci, 404}, {"PUT", "/v2/qits/app/manifests/latest", ci, 400},
	} {
		res, body := do(t, c.method, env.URL+c.path, c.bearer, nil)
		if res.StatusCode != c.want {
			t.Errorf("%s %s: %d, want %d: %s", c.method, c.path, res.StatusCode, c.want, body)
		}
		if res.StatusCode >= 400 && c.method != "HEAD" && !strings.HasPrefix(body, `{"errors":[{"code":"`) {
			t.Errorf("%s %s: the refusal is not the registry's envelope: %s", c.method, c.path, body)
		}
	}
}
