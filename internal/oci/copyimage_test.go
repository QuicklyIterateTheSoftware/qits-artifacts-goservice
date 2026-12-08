package oci

import (
	"errors"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	v1 "github.com/google/go-containerregistry/pkg/v1"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
)

// sizeOf is what an image weighs on the wire: its manifest, its config and
// its layers.
func sizeOf(t testing.TB, img v1.Image) int64 {
	t.Helper()
	m, err := img.RawManifest()
	if err != nil {
		t.Fatal(err)
	}
	c, err := img.RawConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	total := int64(len(m) + len(c))
	layers, _ := img.Layers()
	for _, l := range layers {
		n, err := l.Size()
		if err != nil {
			t.Fatal(err)
		}
		total += n
	}
	return total
}

// blobsOf are the digests of an image's config and layers.
func blobsOf(t testing.TB, img v1.Image) []v1.Hash {
	t.Helper()
	config, err := img.ConfigName()
	if err != nil {
		t.Fatal(err)
	}
	out := []v1.Hash{config}
	layers, _ := img.Layers()
	for _, l := range layers {
		out = append(out, digestOf(t, l))
	}
	return out
}

// failAfter is a Java service that serves a number of blob reads and then
// fails every later one. A negative number serves all.
type failAfter struct {
	java  http.Handler
	blobs atomic.Int64
}

func (f *failAfter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == "GET" && strings.Contains(r.URL.Path, "/blobs/") {
		if left := f.blobs.Load(); left == 0 {
			http.Error(w, "boom", 500)
			return
		} else if left > 0 {
			f.blobs.Add(-1)
		}
	}
	f.java.ServeHTTP(w, r)
}

// An image with two layers is copied whole, with no client read, and is
// local afterwards. The second call does nothing.
func TestCopyImage(t *testing.T) {
	env, g, j, javaHost := startWithJava(t)
	host, agent := hostOf(env.URL), env.Idp.Agent(t)
	who := upstream.Caller{Authorization: "Bearer " + env.Idp.System(t)}
	img := image(t, layer(t, 64<<10), layer(t, 4096))
	mustPush(t, img, javaHost+"/qits/old:1")
	dgst := digestOf(t, img).String()
	j.asked("")

	copied, n, err := g.CopyImage(t.Context(), who, "qits/old", "1")
	if err != nil || !copied || n != sizeOf(t, img) {
		t.Fatalf("copy: %v, %d bytes (want %d), %v", copied, n, sizeOf(t, img), err)
	}
	j.mu.Lock()
	for _, a := range j.auth {
		if a != who.Authorization {
			t.Errorf("the Java service was asked with %q, not with the given credential", a)
		}
	}
	j.mu.Unlock()
	for _, h := range blobsOf(t, img) {
		if !exists(blobPath(env.Data, h)) {
			t.Fatalf("blob %s is not in the store", h)
		}
	}
	// The rows of a copy on a read.
	m, ok := manifestRow(t, env, "old", dgst)
	if !ok || m.Source != SourceUpstream || m.PublishedBy != nil {
		t.Fatalf("the row of the manifest: %+v %v", m, ok)
	}
	if tag, ok := tagRow(t, env, "old", "1"); !ok || tag.Digest != dgst || tag.Source != SourceUpstream || tag.PublishedBy != nil {
		t.Fatalf("the row of the tag: %+v %v", tag, ok)
	}
	if r, err := g.Repair(t.Context()); err != nil || r.Changed() {
		t.Fatalf("repair after a copy: %+v %v", r, err)
	}
	if n := uploadSessions(env.Data, "qits/old"); n != 0 {
		t.Fatalf("%d upload sessions are left", n)
	}

	// Again, by tag and by digest: nothing to do, and nobody is asked.
	j.asked("")
	for _, ref := range []string{"1", dgst} {
		copied, n, err = g.CopyImage(t.Context(), who, "qits/old", ref)
		if err != nil || copied || n != 0 {
			t.Fatalf("second copy of %s: %v, %d bytes, %v", ref, copied, n, err)
		}
	}
	if n := j.asked(""); n != 0 {
		t.Fatalf("the second copy asked the Java service %d times", n)
	}
	// The image is served with the Java service gone.
	j.mode.Store("down")
	mustPullAll(t, host+"/qits/old:1", as(agent))
	mustPullAll(t, host+"/qits/old@"+dgst, as(agent))
	j.mode.Store("")

	// An image that shares a layer: the store has the layer, so it is
	// linked and not fetched again.
	shared, _ := img.Layers()
	second := image(t, shared[0], layer(t, 2048))
	mustPush(t, second, javaHost+"/qits/other:1")
	first, _ := shared[0].Size()
	copied, n, err = g.CopyImage(t.Context(), who, "qits/other", "1")
	if err != nil || !copied || n != sizeOf(t, second)-first {
		t.Fatalf("copy with a shared layer: %v, %d bytes (want %d), %v", copied, n, sizeOf(t, second)-first, err)
	}
	j.mode.Store("down")
	mustPullAll(t, host+"/qits/other:1", as(agent))
}

// An index: every child with its config and layers, then the index.
func TestCopyImageIndex(t *testing.T) {
	env, g, j, javaHost := startWithJava(t)
	host, agent := hostOf(env.URL), env.Idp.Agent(t)
	who := upstream.Caller{Authorization: "Bearer " + env.Idp.System(t)}
	shared := layer(t, 2048)
	amd, arm := image(t, shared, layer(t, 1024)), image(t, shared, layer(t, 1024))
	idx := indexOf(t, amd, arm)
	if err := pushIndex(idx, javaHost+"/qits/multi:1", ""); err != nil {
		t.Fatal(err)
	}
	raw, _ := idx.RawManifest()
	sharedSize, _ := shared.Size()
	want := int64(len(raw)) + sizeOf(t, amd) + sizeOf(t, arm) - sharedSize

	copied, n, err := g.CopyImage(t.Context(), who, "qits/multi", "1")
	if err != nil || !copied || n != want {
		t.Fatalf("copy of an index: %v, %d bytes (want %d), %v", copied, n, want, err)
	}
	manifests, err := g.Manifests(t.Context(), "qits", "multi")
	if err != nil || len(manifests) != 3 {
		t.Fatalf("manifests: %d %v", len(manifests), err)
	}
	for _, child := range []v1.Image{amd, arm} {
		if m, ok := manifestRow(t, env, "multi", digestOf(t, child).String()); !ok || m.Source != SourceUpstream {
			t.Fatalf("the row of a child: %+v %v", m, ok)
		}
	}
	if tag, ok := tagRow(t, env, "multi", "1"); !ok || tag.Digest != digestOf(t, idx).String() {
		t.Fatalf("the row of the tag: %+v %v", tag, ok)
	}
	if r, err := g.Repair(t.Context()); err != nil || r.Changed() {
		t.Fatalf("repair after a copy: %+v %v", r, err)
	}
	j.asked("")
	if copied, n, err = g.CopyImage(t.Context(), who, "qits/multi", "1"); err != nil || copied || n != 0 || j.asked("") != 0 {
		t.Fatalf("second copy of an index: %v, %d bytes, %v", copied, n, err)
	}
	j.mode.Store("down")
	for _, child := range []v1.Image{amd, arm} {
		mustPullAll(t, host+"/qits/multi@"+digestOf(t, child).String(), as(agent))
	}
	if s := status(t, "GET", env.URL+"/v2/qits/multi/manifests/1", agent); s != 200 {
		t.Fatalf("the index with the Java service gone: %d", s)
	}
}

// A half copy is completed: a manifest that a read copied without its
// layers, and a copy that failed half-way.
func TestCopyImageCompletesAHalfCopy(t *testing.T) {
	env, g, j, javaHost := startWithJava(t)
	host, agent := hostOf(env.URL), env.Idp.Agent(t)
	who := upstream.Caller{Authorization: "Bearer " + env.Idp.System(t)}
	img := image(t, layer(t, 64<<10), layer(t, 4096))
	mustPush(t, img, javaHost+"/qits/old:1")
	raw, _ := img.RawManifest()

	// A read copies the manifest only.
	if s := status(t, "HEAD", env.URL+"/v2/qits/old/manifests/1", agent); s != 200 {
		t.Fatalf("HEAD: %d", s)
	}
	j.asked("")
	copied, n, err := g.CopyImage(t.Context(), who, "qits/old", "1")
	if err != nil || !copied || n != sizeOf(t, img)-int64(len(raw)) {
		t.Fatalf("completing a manifest without layers: %v, %d bytes, %v", copied, n, err)
	}
	if asked := j.asked("GET /v2/qits/old/manifests/"); asked != 0 {
		t.Fatalf("the manifest was fetched again (%d times)", asked)
	}
	j.mode.Store("down")
	mustPullAll(t, host+"/qits/old:1", as(agent))
	j.mode.Store("")

	// A copy that fails after the config: the next call fetches the rest.
	img = image(t, layer(t, 8192), layer(t, 4096))
	mustPush(t, img, javaHost+"/qits/half:1")
	blobs := blobsOf(t, img)
	fail := &failAfter{java: j}
	fail.blobs.Store(1)
	env2, g2 := start(t, fail, nil)
	copied, n, err = g2.CopyImage(t.Context(), who, "qits/half", "1")
	if err == nil || !copied || n == 0 {
		t.Fatalf("a copy that fails half-way: %v, %d bytes, %v", copied, n, err)
	}
	if !exists(blobPath(env2.Data, blobs[0])) || exists(blobPath(env2.Data, blobs[1])) {
		t.Fatal("the half copy did not keep exactly the first blob")
	}
	if _, ok := manifestRow(t, env2, "half", digestOf(t, img).String()); ok {
		t.Fatal("the manifest of a half copy has a row")
	}
	if exists(env2.Data + "/oci/docker/registry/v2/repositories/qits/half/_manifests") {
		t.Fatal("the manifest of a half copy is in the store")
	}
	fail.blobs.Store(-1)
	first := n
	copied, n, err = g2.CopyImage(t.Context(), who, "qits/half", "1")
	// The manifest is read again; the first blob is not.
	if raw, _ = img.RawManifest(); err != nil || !copied || first+n != sizeOf(t, img)+int64(len(raw)) {
		t.Fatalf("completing a half copy: %v, %d + %d bytes (image %d), %v", copied, first, n, sizeOf(t, img), err)
	}
	fail.blobs.Store(0)
	mustPullAll(t, hostOf(env2.URL)+"/qits/half:1", as(env2.Idp.Agent(t)))
}

// The answers when there is nothing to copy from.
func TestCopyImageErrors(t *testing.T) {
	env, g, j, javaHost := startWithJava(t)
	who := upstream.Caller{Authorization: "Bearer " + env.Idp.System(t)}
	mustPush(t, image(t, layer(t, 1024)), javaHost+"/qits/old:1")

	// The Java service does not have it.
	for _, ref := range []string{"nothing", "sha256:" + strings.Repeat("a", 64)} {
		copied, n, err := g.CopyImage(t.Context(), who, "qits/old", ref)
		if !errors.Is(err, upstream.ErrNotFound) || copied || n != 0 {
			t.Fatalf("absent %s: %v, %d bytes, %v", ref, copied, n, err)
		}
	}
	if copied, _, err := g.CopyImage(t.Context(), who, "qits/absent", "1"); !errors.Is(err, upstream.ErrNotFound) || copied {
		t.Fatalf("an absent image: %v %v", copied, err)
	}
	// Not an OCI repository, and not a name.
	if _, _, err := g.CopyImage(t.Context(), who, "nothing/old", "1"); !errors.Is(err, repositories.ErrNotFound) {
		t.Fatalf("unknown repository: %v", err)
	}
	if _, _, err := g.CopyImage(t.Context(), who, "old", "1"); err == nil {
		t.Fatal("a name with one part was taken")
	}
	// The Java service is down: an error, and not "absent".
	j.mode.Store("down")
	if copied, _, err := g.CopyImage(t.Context(), who, "qits/old", "1"); err == nil || errors.Is(err, upstream.ErrNotFound) || copied {
		t.Fatalf("with the Java service down: %v %v", copied, err)
	}
	if exists(env.Data + "/oci/docker") {
		t.Fatal("failed copies left files")
	}

	// No Java service is configured.
	off, _ := start(t, nil, nil)
	if copied, n, err := CopyImage(t.Context(), off.Deps, who, "qits/old", "1"); !errors.Is(err, upstream.ErrOff) || copied || n != 0 {
		t.Fatalf("upstream off: %v, %d bytes, %v", copied, n, err)
	}
}

// A layer body that ends early: the copy fails and leaves nothing. The
// next call, with a whole body, copies the image.
func TestCopyImageWithABrokenLayer(t *testing.T) {
	env, _, j, javaHost := startWithJava(t)
	who := upstream.Caller{Authorization: "Bearer " + env.Idp.System(t)}
	img := image(t, layer(t, 64<<10))
	mustPush(t, img, javaHost+"/qits/old:1")

	j.mode.Store("cut")
	copied, n, err := CopyImage(t.Context(), env.Deps, who, "qits/old", "1")
	if !errors.Is(err, upstream.ErrBroken) || copied {
		t.Fatalf("a cut layer: %v, %d bytes, %v", copied, n, err)
	}
	if exists(env.Data + "/oci/docker/registry/v2/blobs") {
		t.Fatal("a cut copy left a blob")
	}
	if exists(env.Data + "/oci/docker/registry/v2/repositories/qits/old/_manifests") {
		t.Fatal("a cut copy stored the manifest")
	}
	if _, ok := manifestRow(t, env, "old", digestOf(t, img).String()); ok {
		t.Fatal("a cut copy wrote a manifest row")
	}
	if _, ok := tagRow(t, env, "old", "1"); ok {
		t.Fatal("a cut copy wrote a tag row")
	}
	if n := uploadSessions(env.Data, "qits/old"); n != 0 {
		t.Fatalf("a cut copy left %d upload sessions", n)
	}
	if tmp, _ := os.ReadDir(env.Data + "/.tmp"); len(tmp) != 0 {
		t.Fatalf("a cut copy left %d temp files", len(tmp))
	}
	j.mode.Store("")
	if copied, n, err = CopyImage(t.Context(), env.Deps, who, "qits/old", "1"); err != nil || !copied || n != sizeOf(t, img) {
		t.Fatalf("the copy after the cut: %v, %d bytes, %v", copied, n, err)
	}
	j.mode.Store("down")
	mustPullAll(t, hostOf(env.URL)+"/qits/old:1", as(env.Idp.Agent(t)))
}
