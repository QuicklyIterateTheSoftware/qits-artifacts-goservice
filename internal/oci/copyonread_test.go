package oci

import (
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

// java stands in for the Java service: a registry that holds images, and
// that a test can break.
type java struct {
	inner http.Handler
	mode  atomic.Value // "", "down", "500", "cut", "slow"
	mu    sync.Mutex
	seen  []string // "METHOD path"
	auth  []string
}

func newJava() *java {
	j := &java{inner: registry.New(registry.Logger(log.New(io.Discard, "", 0)))}
	j.mode.Store("")
	return j
}

func (j *java) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	j.mu.Lock()
	j.seen = append(j.seen, r.Method+" "+r.URL.Path)
	j.auth = append(j.auth, r.Header.Get("Authorization"))
	j.mu.Unlock()
	switch j.mode.Load() {
	case "down": // the connection dies with no answer
		if c, _, err := w.(http.Hijacker).Hijack(); err == nil {
			c.Close()
		}
		return
	case "500":
		http.Error(w, "boom", 500)
		return
	case "slow":
		select {
		case <-r.Context().Done():
		case <-time.After(30 * time.Second):
		}
		return
	case "cut": // a blob body that ends early
		if r.Method == "GET" && strings.Contains(r.URL.Path, "/blobs/") {
			w.Header().Set("Content-Length", "100000")
			w.WriteHeader(200)
			_, _ = w.Write(make([]byte, 100))
			return
		}
	}
	j.inner.ServeHTTP(w, r)
}

// asked counts the requests the Java service got whose "METHOD path" has
// the prefix, and forgets all of them.
func (j *java) asked(prefix string) int {
	j.mu.Lock()
	defer j.mu.Unlock()
	n := 0
	for _, s := range j.seen {
		if strings.HasPrefix(s, prefix) {
			n++
		}
	}
	j.seen, j.auth = nil, nil
	return n
}

// startWithJava runs the service with a Java service behind it.
func startWithJava(t testing.TB) (*testkit.Env, *Registry, *java, string) {
	t.Helper()
	j := newJava()
	env, g := start(t, j, nil)
	return env, g, j, hostOf(env.Deps.Config.JavaOrigin)
}

// An image only the Java service holds is pulled through this registry,
// with the service's own bearer, and is local afterwards.
func TestCopyOnRead(t *testing.T) {
	env, g, j, javaHost := startWithJava(t)
	host, agent := hostOf(env.URL), env.Idp.Agent(t)
	l1, l2 := layer(t, 64<<10), layer(t, 4096)
	img := image(t, l1, l2)
	mustPush(t, img, javaHost+"/qits/old:1")
	dgst := digestOf(t, img).String()
	j.asked("")

	// HEAD counts what the Java service holds as present, and copies it.
	res, _ := do(t, "HEAD", env.URL+"/v2/qits/old/manifests/1", agent, nil)
	if res.StatusCode != 200 || res.Header.Get("Docker-Content-Digest") != dgst {
		t.Fatalf("HEAD of a manifest only the Java service holds: %d %v", res.StatusCode, res.Header)
	}
	j.mu.Lock()
	for _, a := range j.auth {
		if a != "Bearer "+env.Idp.Own(t) {
			t.Errorf("the Java service was asked with %q, not with the service's own bearer", a)
		}
	}
	j.mu.Unlock()
	m, ok := manifestRow(t, env, "old", dgst)
	if !ok || m.Source != SourceUpstream || m.PublishedBy != nil {
		t.Fatalf("the row of a copied manifest: %+v %v", m, ok)
	}
	if tag, ok := tagRow(t, env, "old", "1"); !ok || tag.Digest != dgst || tag.Source != SourceUpstream || tag.PublishedBy != nil {
		t.Fatalf("the row of a copied tag: %+v %v", tag, ok)
	}
	if exists(blobPath(env.Data, digestOf(t, l1))) {
		t.Fatal("a layer was copied before anyone asked for it")
	}

	mustPullAll(t, host+"/qits/old:1", as(agent))
	for _, l := range []interface{ Digest() (v1.Hash, error) }{l1, l2} {
		// The store commit ends a moment after the client has its last byte.
		eventually(t, "a pulled layer is in the store", func() bool { return exists(blobPath(env.Data, digestOf(t, l))) })
	}
	if n := j.asked("GET /v2/qits/old/blobs/"); n != 3 {
		t.Fatalf("the Java service served %d blobs, want 3", n)
	}
	// The second pull is local.
	mustPullAll(t, host+"/qits/old:1", as(agent))
	if n := j.asked(""); n != 0 {
		t.Fatalf("the second pull asked the Java service %d times", n)
	}
	// And works with the Java service gone.
	j.mode.Store("down")
	mustPullAll(t, host+"/qits/old@"+dgst, as(agent))
	mustPullAll(t, host+"/qits/old:1", as(agent))
	j.mode.Store("")

	// The copy counts in the explorer's reads, and nothing needs repair.
	images, _ := g.Images(t.Context(), "qits")
	if len(images) != 1 || images[0].Name != "old" || images[0].TagCount != 1 {
		t.Fatalf("images: %s", dump(images))
	}
	if r, err := g.Repair(t.Context()); err != nil || r.Changed() {
		t.Fatalf("repair after a copy: %+v %v", r, err)
	}
	// What neither side holds is a plain 404.
	if s := status(t, "GET", env.URL+"/v2/qits/old/manifests/nothing", agent); s != 404 {
		t.Fatalf("absent on both sides: %d", s)
	}
	if s := status(t, "GET", env.URL+"/v2/qits/old/blobs/sha256:"+strings.Repeat("a", 64), agent); s != 404 {
		t.Fatalf("an absent blob: %d", s)
	}
}

// HEAD and Range reads of a blob only the Java service holds: the blob is
// stored whole first, then served from the store.
func TestCopyOnReadHEADAndRange(t *testing.T) {
	env, _, j, javaHost := startWithJava(t)
	agent := env.Idp.Agent(t)
	l1, l2 := layer(t, 64<<10), layer(t, 64<<10)
	mustPush(t, image(t, l1, l2), javaHost+"/qits/old:1")
	h1, h2 := digestOf(t, l1), digestOf(t, l2)
	size, _ := l1.Size()

	res, _ := do(t, "HEAD", env.URL+"/v2/qits/old/blobs/"+h1.String(), agent, nil)
	if res.StatusCode != 200 || res.ContentLength != size || res.Header.Get("Docker-Content-Digest") != h1.String() {
		t.Fatalf("HEAD: %d %v", res.StatusCode, res.Header)
	}
	if !exists(blobPath(env.Data, h1)) {
		t.Fatal("a HEAD said present and stored nothing")
	}
	res, body := do(t, "GET", env.URL+"/v2/qits/old/blobs/"+h2.String(), agent, nil, "Range: bytes=10-109")
	if res.StatusCode != 206 || len(body) != 100 || !exists(blobPath(env.Data, h2)) {
		t.Fatalf("Range: %d, %d bytes", res.StatusCode, len(body))
	}
	j.asked("")
	res, body = do(t, "GET", env.URL+"/v2/qits/old/blobs/"+h1.String(), agent, nil)
	if res.StatusCode != 200 || blobOf([]byte(body)).digest != h1.String() || j.asked("") != 0 {
		t.Fatalf("GET after the HEAD: %d, %d bytes", res.StatusCode, len(body))
	}
}

// The tag list is the union of both sides.
func TestTagsAreTheUnion(t *testing.T) {
	env, _, j, javaHost := startWithJava(t)
	host, ci := hostOf(env.URL), env.Idp.CIRun(t)
	img := image(t, layer(t, 512))
	mustPush(t, img, javaHost+"/qits/app:old")
	mustPush(t, img, javaHost+"/qits/app:both")
	mustPush(t, image(t, layer(t, 512)), host+"/qits/app:new", as(ci))
	mustPush(t, image(t, layer(t, 512)), host+"/qits/app:both", as(ci))

	res, body := do(t, "GET", env.URL+"/v2/qits/app/tags/list?n=1000", ci, nil)
	if res.StatusCode != 200 || strings.TrimSpace(body) != `{"name":"qits/app","tags":["both","new","old"]}` {
		t.Fatalf("union: %d %s", res.StatusCode, body)
	}
	// Only the Java service knows the image; and nobody does.
	mustPush(t, img, javaHost+"/qits/elsewhere:1")
	if _, body = do(t, "GET", env.URL+"/v2/qits/elsewhere/tags/list", ci, nil); strings.TrimSpace(body) != `{"name":"qits/elsewhere","tags":["1"]}` {
		t.Fatalf("upstream only: %s", body)
	}
	if res, body = do(t, "GET", env.URL+"/v2/qits/nobody/tags/list", ci, nil); res.StatusCode != 200 || strings.TrimSpace(body) != `{"name":"qits/nobody","tags":[]}` {
		t.Fatalf("nobody: %d %s", res.StatusCode, body)
	}
	// The Java service fails: a name held here lists its own tags alone; a
	// name held only there is a 502, never an empty list.
	for _, mode := range []string{"down", "500"} {
		j.mode.Store(mode)
		env.Deps.Upstream.Resume()
		if res, body = do(t, "GET", env.URL+"/v2/qits/app/tags/list", ci, nil); res.StatusCode != 200 || strings.TrimSpace(body) != `{"name":"qits/app","tags":["both","new"]}` {
			t.Fatalf("tags with the Java service %s: %d %s", mode, res.StatusCode, body)
		}
		env.Deps.Upstream.Resume()
		if res, body = do(t, "GET", env.URL+"/v2/qits/elsewhere/tags/list", ci, nil); res.StatusCode != 502 || !strings.Contains(body, `"code":"UNAVAILABLE"`) {
			t.Fatalf("tags of a name held only there with the Java service %s: %d %s", mode, res.StatusCode, body)
		}
	}
}

// A read that misses here while the Java service cannot answer is a 502,
// never a 404. Nothing half is left behind.
func TestAReadMissWithABrokenUpstream(t *testing.T) {
	env, _, j, javaHost := startWithJava(t)
	host, agent, ci, system := hostOf(env.URL), env.Idp.Agent(t), env.Idp.CIRun(t), env.Idp.System(t)
	l := layer(t, 64<<10)
	img := image(t, l)
	mustPush(t, img, javaHost+"/qits/old:1")
	h := digestOf(t, l)

	for _, mode := range []string{"down", "500"} {
		j.mode.Store(mode)
		for _, path := range []string{"/v2/qits/old/manifests/1", "/v2/qits/old/manifests/" + digestOf(t, img).String(), "/v2/qits/old/blobs/" + h.String()} {
			res, body := do(t, "GET", env.URL+path, agent, nil)
			if res.StatusCode != 502 || !strings.Contains(body, `"code":"UNAVAILABLE"`) {
				t.Fatalf("%s, GET %s: %d %s", mode, path, res.StatusCode, body)
			}
		}
		// A presence check by a service fails closed; a CI run's check
		// before its push reads "absent", and so does every blob check.
		if s := status(t, "HEAD", env.URL+"/v2/qits/old/manifests/1", system); s != 502 {
			t.Fatalf("%s, HEAD manifest as a service: %d", mode, s)
		}
		if s := status(t, "HEAD", env.URL+"/v2/qits/old/manifests/1", ci); s != 404 {
			t.Fatalf("%s, HEAD manifest as a CI run: %d", mode, s)
		}
		if s := status(t, "HEAD", env.URL+"/v2/qits/old/blobs/"+h.String(), ci); s != 404 {
			t.Fatalf("%s, HEAD blob: %d", mode, s)
		}
	}
	// A body that ends early: the client sees a broken download, the store
	// keeps nothing, and the next read is whole.
	j.mode.Store("cut")
	if _, err := crane.Pull(host+"/qits/old:1", as(agent)); err == nil {
		img, _ := crane.Pull(host+"/qits/old:1", as(agent))
		if pullAll(img) == nil {
			t.Fatal("a cut blob was pulled whole")
		}
	}
	if exists(blobPath(env.Data, h)) {
		t.Fatal("a cut blob was stored")
	}
	if s := status(t, "HEAD", env.URL+"/v2/qits/old/blobs/"+h.String(), agent); s != 404 || exists(blobPath(env.Data, h)) {
		t.Fatalf("HEAD of a blob the Java service cuts: %d", s)
	}
	j.mode.Store("")
	mustPullAll(t, host+"/qits/old:1", as(agent))
	eventually(t, "the copies leave no upload session", func() bool {
		uploads, _ := os.ReadDir(env.Data + "/oci/docker/registry/v2/repositories/qits/old/_uploads")
		return len(uploads) == 0
	})
}

// A push does not depend on the Java service: down, failing or slow, the
// push goes through, and in good time.
func TestAPushWithABrokenUpstream(t *testing.T) {
	env, _, j, _ := startWithJava(t)
	host, ci := hostOf(env.URL), env.Idp.CIRun(t)
	old := probeTimeout
	probeTimeout = 300 * time.Millisecond
	defer func() { probeTimeout = old }()
	for i, mode := range []string{"down", "500", "slow"} {
		j.mode.Store(mode)
		began := time.Now()
		ref := host + "/qits/app:" + mode
		mustPush(t, image(t, layer(t, 4096), layer(t, 4096)), ref, as(ci))
		if took := time.Since(began); took > 10*time.Second {
			t.Fatalf("a push with the Java service %s took %s", mode, took)
		}
		mustPullAll(t, ref, as(ci))
		// A mount whose source is not here is a plain session start.
		res, _ := do(t, "POST", env.URL+"/v2/qits/app/blobs/uploads/?mount=sha256:"+strings.Repeat(string(rune('a'+i)), 64)+"&from=qits/base", ci, nil)
		if res.StatusCode != 202 {
			t.Fatalf("mount with the Java service %s: %d", mode, res.StatusCode)
		}
	}
	// Uploads and manifest PUTs never ask the Java service.
	j.mode.Store("")
	j.asked("")
	mustPush(t, image(t, layer(t, 4096)), host+"/qits/quiet:1", as(ci))
	if n := j.asked("POST") + j.asked("PATCH") + j.asked("PUT"); n != 0 {
		t.Fatalf("the Java service got %d writes", n)
	}
}

// A push that reuses a layer only the Java service holds: crane's HEAD
// finds it, this registry copies it, and the manifest PUT verifies.
func TestAPushReusesAnUpstreamLayer(t *testing.T) {
	env, _, _, javaHost := startWithJava(t)
	host, ci := hostOf(env.URL), env.Idp.CIRun(t)
	base := layer(t, 64<<10)
	mustPush(t, image(t, base), javaHost+"/qits/app:old")
	mustPush(t, image(t, base, layer(t, 4096)), host+"/qits/app:new", as(ci))
	if !exists(blobPath(env.Data, digestOf(t, base))) {
		t.Fatal("the reused layer is not in the store")
	}
	mustPullAll(t, host+"/qits/app:new", as(ci))
}
