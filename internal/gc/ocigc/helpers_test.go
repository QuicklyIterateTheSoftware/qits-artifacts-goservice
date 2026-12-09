package ocigc

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/types"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/pins"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/settings"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/oci"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// world is a running service with the seeded repositories and the OCI
// family, behind the real gate and the real publish guard.
type world struct {
	t    testing.TB
	env  *testkit.Env
	g    *oci.Registry
	host string
	// ci pushes; reader pulls. A pull with the CI token could make an old
	// blob young again (the store touches a blob a pusher asks for).
	ci, reader string
}

func start(t testing.TB) *world {
	t.Helper()
	env := testkit.Start(t, testkit.Options{Families: []app.Family{repositories.Family(), oci.Family()}})
	g, err := oci.For(env.Deps)
	if err != nil {
		t.Fatal(err)
	}
	return &world{t: t, env: env, g: g, host: strings.TrimPrefix(env.URL, "http://"), ci: env.Idp.CIRun(t), reader: env.Idp.Agent(t)}
}

func (w *world) auth(token string) crane.Option { return crane.WithAuth(&authn.Bearer{Token: token}) }

// newImage is an OCI image with one random layer of the size.
func newImage(t testing.TB, size int64) v1.Image {
	t.Helper()
	l, err := random.Layer(size, "application/vnd.oci.image.layer.v1.tar+gzip")
	if err != nil {
		t.Fatal(err)
	}
	return imageOf(t, l)
}

func imageOf(t testing.TB, layers ...v1.Layer) v1.Image {
	t.Helper()
	img, err := mutate.AppendLayers(empty.Image, layers...)
	if err != nil {
		t.Fatal(err)
	}
	return mutate.ConfigMediaType(mutate.MediaType(img, types.OCIManifestSchema1), types.OCIConfigJSON)
}

func digestOf(t testing.TB, d interface{ Digest() (v1.Hash, error) }) string {
	t.Helper()
	h, err := d.Digest()
	if err != nil {
		t.Fatal(err)
	}
	return h.String()
}

// blobsOf are the digests an image needs: manifest, config, layers.
func blobsOf(t testing.TB, img v1.Image) []string {
	t.Helper()
	cfg, err := img.ConfigName()
	if err != nil {
		t.Fatal(err)
	}
	out := []string{digestOf(t, img), cfg.String()}
	layers, err := img.Layers()
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range layers {
		out = append(out, digestOf(t, l))
	}
	return out
}

// push pushes a fresh image to qits/<image>:<tag> through /v2/ and returns it.
func (w *world) push(image, tag string) v1.Image {
	w.t.Helper()
	img := newImage(w.t, 600)
	w.pushAs(img, image, tag)
	return img
}

func (w *world) pushAs(img v1.Image, image, tag string) {
	w.t.Helper()
	if err := crane.Push(img, w.host+"/qits/"+image+":"+tag, w.auth(w.ci)); err != nil {
		w.t.Fatalf("push %s:%s: %v", image, tag, err)
	}
}

// pushWithLayer pushes an image of the given layer and a fresh one.
func (w *world) pushWithLayer(image, tag string, shared v1.Layer) v1.Image {
	w.t.Helper()
	own, err := random.Layer(650, "application/vnd.oci.image.layer.v1.tar+gzip")
	if err != nil {
		w.t.Fatal(err)
	}
	img := imageOf(w.t, shared, own)
	w.pushAs(img, image, tag)
	return img
}

// pushUntagged pushes a fresh image by digest: a manifest no tag names.
func (w *world) pushUntagged(image string) v1.Image {
	w.t.Helper()
	img := newImage(w.t, 700)
	if err := crane.Push(img, w.host+"/qits/"+image+"@"+digestOf(w.t, img), w.auth(w.ci)); err != nil {
		w.t.Fatalf("push by digest: %v", err)
	}
	return img
}

// pushIndex pushes a two-platform index by tag, children first.
func (w *world) pushIndex(image, tag string) (idx v1.ImageIndex, children []v1.Image) {
	w.t.Helper()
	children = []v1.Image{newImage(w.t, 500), newImage(w.t, 500)}
	var adds []mutate.IndexAddendum
	for i, img := range children {
		adds = append(adds, mutate.IndexAddendum{Add: img, Descriptor: v1.Descriptor{
			Platform: &v1.Platform{OS: "linux", Architecture: []string{"amd64", "arm64"}[i]},
		}})
	}
	idx = mutate.IndexMediaType(mutate.AppendManifests(empty.Index, adds...), types.OCIImageIndex)
	ref, err := name.ParseReference(w.host + "/qits/" + image + ":" + tag)
	if err != nil {
		w.t.Fatal(err)
	}
	if err := remote.WriteIndex(ref, idx, remote.WithAuth(&authn.Bearer{Token: w.ci})); err != nil {
		w.t.Fatal(err)
	}
	return idx, children
}

// uploadBlob uploads a blob that no manifest names, and returns its digest.
func (w *world) uploadBlob(image string) string {
	w.t.Helper()
	l, err := random.Layer(400, "application/vnd.oci.image.layer.v1.tar+gzip")
	if err != nil {
		w.t.Fatal(err)
	}
	repo, err := name.NewRepository(w.host + "/qits/" + image)
	if err != nil {
		w.t.Fatal(err)
	}
	if err := remote.WriteLayer(repo, l, remote.WithAuth(&authn.Bearer{Token: w.ci})); err != nil {
		w.t.Fatal(err)
	}
	return digestOf(w.t, l)
}

// pulls reports whether the reference pulls whole: manifest, config, layers.
func (w *world) pulls(ref string) bool {
	w.t.Helper()
	img, err := crane.Pull(w.host+"/qits/"+ref, w.auth(w.reader))
	if err != nil {
		return false
	}
	if _, err := img.RawConfigFile(); err != nil {
		return false
	}
	layers, err := img.Layers()
	if err != nil {
		return false
	}
	for _, l := range layers {
		rc, err := l.Compressed()
		if err != nil {
			return false
		}
		_, err = io.Copy(io.Discard, rc)
		rc.Close()
		if err != nil {
			return false
		}
	}
	return true
}

// onDisk reports whether the store holds the blob's file.
func (w *world) onDisk(digest string) bool {
	hex := strings.TrimPrefix(digest, "sha256:")
	_, err := os.Stat(filepath.Join(w.env.Data, "oci/docker/registry/v2/blobs/sha256", hex[:2], hex, "data"))
	return err == nil
}

// revisionLinked reports whether the store has the manifest in the image.
func (w *world) revisionLinked(image, digest string) bool {
	hex := strings.TrimPrefix(digest, "sha256:")
	_, err := os.Stat(filepath.Join(w.env.Data, "oci/docker/registry/v2/repositories/qits", image, "_manifests/revisions/sha256", hex, "link"))
	return err == nil
}

// tagOnDisk reports whether the store has the tag.
func (w *world) tagOnDisk(image, tag string) bool {
	_, err := os.Stat(filepath.Join(w.env.Data, "oci/docker/registry/v2/repositories/qits", image, "_manifests/tags", tag, "current/link"))
	return err == nil
}

func (w *world) tagRow(image, tag string) (store.OciTag, bool) {
	row, err := store.New(w.env.Pool).OciGetTag(context.Background(), store.OciGetTagParams{Repository: "qits", Image: image, Tag: tag})
	return row, err == nil
}

func (w *world) manifestRow(image, digest string) bool {
	_, err := store.New(w.env.Pool).OciGetManifest(context.Background(), store.OciGetManifestParams{Repository: "qits", Image: image, Digest: digest})
	return err == nil
}

func (w *world) exec(sql string, args ...any) {
	w.t.Helper()
	if _, err := w.env.Pool.Exec(context.Background(), sql, args...); err != nil {
		w.t.Fatal(err)
	}
}

// age makes every row and every file of the store look old: nothing is
// inside a grace period after it. HTTP cannot set a publish time.
func (w *world) age(by time.Duration) {
	w.t.Helper()
	at := time.Now().Add(-by)
	w.exec(`update oci_tag set updated_at = $1`, at)
	w.exec(`update oci_manifest set created_at = $1, pushed_at = $1`, at)
	err := filepath.WalkDir(filepath.Join(w.env.Data, "oci", "docker"), func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		return os.Chtimes(path, at, at)
	})
	if err != nil {
		w.t.Fatal(err)
	}
}

// setTag sets when a tag was pushed and, with accessedDays >= 0, last read.
func (w *world) setTag(image, tag string, days, accessedDays int) {
	w.t.Helper()
	w.exec(`update oci_tag set updated_at = now() - make_interval(days => $3) where repository = 'qits' and image = $1 and tag = $2`, image, tag, days)
	if accessedDays >= 0 {
		w.exec(`update oci_tag set accessed_at = now() - make_interval(days => $3) where repository = 'qits' and image = $1 and tag = $2`, image, tag, accessedDays)
	}
}

// run is one GC run: an adapter and the plan the engine makes of its facts.
type run struct {
	a    *Adapter
	plan engine.Plan
}

// plan makes the adapter of one run and the plan at a zero window, as the
// shipped configuration has it.
func (w *world) plan(p *pins.Pins) run {
	w.t.Helper()
	ctx := context.Background()
	a := New(w.env.Deps, settings.Defaults("example.test"))
	candidates, err := a.Enumerate(ctx)
	if err != nil {
		w.t.Fatal(err)
	}
	pinned, err := a.PinnedBy(ctx, candidates, p)
	if err != nil {
		w.t.Fatal(err)
	}
	held, err := a.Held(ctx)
	if err != nil {
		w.t.Fatal(err)
	}
	return run{a, engine.OwnPlan(a.Less, candidates, 0, time.Now(), engine.Keeps(pinned, p), held)}
}

// delete applies the plan with the grace period.
func (w *world) delete(r run, grace time.Duration) engine.Applied {
	w.t.Helper()
	applied, err := r.a.Delete(context.Background(), r.plan, engine.GraceAt(time.Now(), grace))
	if err != nil {
		w.t.Fatal(err)
	}
	return applied
}

func deadOf(p engine.Plan) []string {
	out := []string{}
	for _, d := range p.Dead {
		out = append(out, d.Identity.Identity)
	}
	return out
}

func named(ids []engine.Identity) []string {
	out := []string{}
	for _, id := range ids {
		out = append(out, id.Identity)
	}
	return out
}

// ruleOf is the rule of an identity in the plan, and whether it is dead.
func ruleOf(p engine.Plan, identity string) (rule string, dead bool) {
	for _, d := range p.Dead {
		if d.Identity.Identity == identity {
			return d.Rule, true
		}
	}
	for _, k := range p.Kept {
		if k.Identity == identity {
			return k.Rule, false
		}
	}
	return "", false
}

func retains(p engine.Plan, digest string) bool {
	_, ok := p.Retained["oci:"+strings.TrimPrefix(digest, "sha256:")]
	return ok
}

func freedIDs(a engine.Applied) []string {
	out := []string{}
	for _, b := range a.Freed {
		out = append(out, "sha256:"+b.ID)
	}
	sort.Strings(out)
	return out
}

func sorted(in ...string) []string {
	out := append([]string{}, in...)
	sort.Strings(out)
	return out
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
