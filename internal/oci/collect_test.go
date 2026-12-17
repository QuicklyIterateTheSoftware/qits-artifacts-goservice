package oci

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	storagedriver "github.com/distribution/distribution/v3/registry/storage/driver"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

// Two images share a layer. One image is collected: its own layer, config
// and manifest leave the volume, the shared layer stays, the other image
// still pulls, and the collected one can be pushed again.
func TestCollectSharedLayer(t *testing.T) {
	env, g := start(t, nil)
	host, ci := hostOf(env.URL), env.Idp.CIRun(t)
	shared, onlyA, onlyB := layer(t, 4096), layer(t, 2048), layer(t, 1024)
	a, b := image(t, shared, onlyA), image(t, shared, onlyB)
	mustPush(t, a, host+"/qits/a:1", as(ci))
	mustPush(t, b, host+"/qits/b:1", as(ci))
	aDigest := digestOf(t, a).String()

	got, err := g.Collect(t.Context(), Collection{
		Tags:      []TagRef{{"qits", "a", "1"}},
		Manifests: []ManifestRef{{"qits", "a", aDigest}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Tags) != 1 || len(got.Manifests) != 1 || len(got.Kept) != 0 {
		t.Fatalf("collected: %s", dump(got))
	}
	// The manifest, the config and the layer of A; with their sizes.
	aSize, _ := onlyA.Size()
	rawA, _ := a.RawManifest()
	cfgA, _ := a.RawConfigFile()
	if len(got.Blobs) != 3 || got.BlobBytes != aSize+int64(len(rawA)+len(cfgA)) {
		t.Fatalf("blobs: %s", dump(got))
	}
	if exists(blobPath(env.Data, digestOf(t, onlyA))) || !exists(blobPath(env.Data, digestOf(t, shared))) || !exists(blobPath(env.Data, digestOf(t, onlyB))) {
		t.Fatal("the wrong files left the volume")
	}
	mustPullAll(t, host+"/qits/b:1", as(ci))
	if s := status(t, "HEAD", env.URL+"/v2/qits/a/blobs/"+digestOf(t, onlyA).String(), ci); s != 404 {
		t.Fatalf("HEAD of a swept blob: %d", s)
	}
	if s := status(t, "GET", env.URL+"/v2/qits/a/manifests/1", ci); s != 404 {
		t.Fatalf("GET of a collected tag: %d", s)
	}
	if _, ok := manifestRow(t, env, "a", aDigest); ok {
		t.Fatal("the manifest row stayed")
	}
	if _, ok := tagRow(t, env, "a", "1"); ok {
		t.Fatal("the tag row stayed")
	}
	// The rows and the store agree.
	if r, err := g.Repair(t.Context()); err != nil || r.Changed() {
		t.Fatalf("repair after a collection: %+v %v", r, err)
	}
	mustPush(t, a, host+"/qits/a:1", as(ci))
	mustPullAll(t, host+"/qits/a:1", as(ci))
}

// What the store refuses to remove, whatever the caller decided.
func TestCollectKeepsWhatWouldBreak(t *testing.T) {
	env, g := start(t, nil)
	host, ci := hostOf(env.URL), env.Idp.CIRun(t)
	img := image(t, layer(t, 1024))
	mustPush(t, img, host+"/qits/app:1", as(ci))
	amd, arm := image(t, layer(t, 512)), image(t, layer(t, 512))
	idx := indexOf(t, amd, arm)
	if err := pushIndex(idx, host+"/qits/multi:1", ci); err != nil {
		t.Fatal(err)
	}
	idxDigest, amdDigest, armDigest := digestOf(t, idx).String(), digestOf(t, amd).String(), digestOf(t, arm).String()

	got, err := g.Collect(t.Context(), Collection{
		Tags: []TagRef{{"qits", "app", "nothing"}},
		Manifests: []ManifestRef{
			{"qits", "app", digestOf(t, img).String()}, // a tag names it
			{"qits", "multi", amdDigest},               // an index names it
			{"qits", "multi", "sha256:" + strings.Repeat("0", 64)},
		},
	})
	if err != nil || len(got.Tags)+len(got.Manifests)+len(got.Blobs) != 0 || len(got.Kept) != 4 {
		t.Fatalf("collected: %s %v", dump(got), err)
	}
	reasons := map[string]bool{}
	for _, k := range got.Kept {
		reasons[k.Reason] = true
	}
	for _, want := range []string{"no such tag in the store", "the tag 1 still names it", "the index " + idxDigest + " still names it", "no such manifest in the store"} {
		if !reasons[want] {
			t.Errorf("missing reason %q in %s", want, dump(got.Kept))
		}
	}
	mustPullAll(t, host+"/qits/app:1", as(ci))

	// Within the grace period a manifest is kept: it may have been pushed
	// again a moment ago.
	got, err = g.Collect(t.Context(), Collection{Tags: []TagRef{{"qits", "app", "1"}}, Manifests: []ManifestRef{{"qits", "app", digestOf(t, img).String()}}, Grace: time.Hour})
	if err != nil || len(got.Tags) != 1 || len(got.Manifests) != 0 || got.Kept[0].Reason != "pushed within the grace period" {
		t.Fatalf("in grace: %s %v", dump(got), err)
	}

	// The whole multi-platform image in one call, the children named
	// first: the index goes, then its children.
	got, err = g.Collect(t.Context(), Collection{
		Tags:      []TagRef{{"qits", "multi", "1"}},
		Manifests: []ManifestRef{{"qits", "multi", amdDigest}, {"qits", "multi", armDigest}, {"qits", "multi", idxDigest}},
	})
	if err != nil || len(got.Manifests) != 3 || len(got.Kept) != 0 {
		t.Fatalf("index and children: %s %v", dump(got), err)
	}
	if ms, _ := g.Manifests(t.Context(), "qits", "multi"); len(ms) != 0 {
		t.Fatalf("rows left: %s", dump(ms))
	}
	if r, err := g.Repair(t.Context()); err != nil || r.Changed() {
		t.Fatalf("repair after a collection: %+v %v", r, err)
	}
}

// A push in flight: the layers are uploaded, the manifest is not there
// yet. A sweep with a grace period keeps them and the push ends well. A
// sweep without one removes them, and the manifest PUT is refused cleanly.
func TestSweepGracePeriod(t *testing.T) {
	env, g := start(t, nil)
	ci := env.Idp.CIRun(t)
	config, l := randomBlob(t, 200), randomBlob(t, 4096)
	uploadBlob(t, env.URL, "qits/app", ci, config)
	uploadBlob(t, env.URL, "qits/app", ci, l)

	got, err := g.Collect(t.Context(), Collection{Grace: time.Hour})
	if err != nil || len(got.Blobs) != 0 {
		t.Fatalf("a sweep with a grace period removed young blobs: %s %v", dump(got), err)
	}
	m := manifestOf(config, l)
	if s, body := putManifest(t, env.URL, "qits/app", "1", ci, m); s != 201 {
		t.Fatalf("manifest PUT after the sweep: %d %s", s, body)
	}

	// Another push, and this time the files are old (a push that stood
	// still for longer than the grace period).
	config2, l2 := randomBlob(t, 200), randomBlob(t, 4096)
	uploadBlob(t, env.URL, "qits/app", ci, config2)
	uploadBlob(t, env.URL, "qits/app", ci, l2)
	for _, b := range []blob{config2, l2} {
		age(t, blobFileOf(env, b.digest), 2*time.Hour)
		age(t, env.Data+"/oci/docker/registry/v2/repositories/qits/app/_layers/sha256/"+strings.TrimPrefix(b.digest, "sha256:")+"/link", 2*time.Hour)
	}
	got, err = g.Collect(t.Context(), Collection{Grace: time.Hour})
	if err != nil || len(got.Blobs) != 2 || got.BlobBytes != 4296 {
		t.Fatalf("old unnamed blobs stayed: %s %v", dump(got), err)
	}
	// Named blobs stay, however old.
	if !exists(blobFileOf(env, l.digest)) {
		t.Fatal("a named layer was swept")
	}
	s, body := putManifest(t, env.URL, "qits/app", "2", ci, manifestOf(config2, l2))
	if s != 400 || !strings.Contains(body, "MANIFEST_BLOB_UNKNOWN") {
		t.Fatalf("a manifest that names swept blobs: %d %s", s, body)
	}
	if _, ok := tagRow(t, env, "app", "2"); ok {
		t.Fatal("a refused manifest got a tag row")
	}
}

// With distribution's in-memory blob-descriptor cache, a sweep leaves the
// registry able to accept a manifest whose layer is gone, and to mount it.
// The cache is off; this test is the guard (and the check for an upgrade of
// distribution): after a sweep both are refused.
func TestTheDescriptorCacheStaysOff(t *testing.T) {
	env, g := start(t, nil)
	ci := env.Idp.CIRun(t)
	config, l := randomBlob(t, 200), randomBlob(t, 4096)
	uploadBlob(t, env.URL, "qits/app", ci, config)
	uploadBlob(t, env.URL, "qits/app", ci, l)
	// Warm every cache there could be.
	for range 2 {
		if s := status(t, "HEAD", env.URL+"/v2/qits/app/blobs/"+l.digest, ci); s != 200 {
			t.Fatalf("HEAD before the sweep: %d", s)
		}
	}
	// The files were touched by the HEAD of a pusher; make them old again.
	for _, b := range []blob{config, l} {
		age(t, blobFileOf(env, b.digest), 2*time.Hour)
	}
	if got, err := g.Collect(t.Context(), Collection{}); err != nil || len(got.Blobs) != 2 {
		t.Fatalf("sweep: %s %v", dump(got), err)
	}
	if s := status(t, "HEAD", env.URL+"/v2/qits/app/blobs/"+l.digest, ci); s != 404 {
		t.Fatalf("HEAD after the sweep: %d", s)
	}
	if s, body := putManifest(t, env.URL, "qits/app", "1", ci, manifestOf(config, l)); s != 400 || !strings.Contains(body, "MANIFEST_BLOB_UNKNOWN") {
		t.Fatalf("a manifest with a swept layer was accepted: %d %s", s, body)
	}
	if s := status(t, "POST", env.URL+"/v2/qits/other/blobs/uploads/?mount="+l.digest+"&from=qits/app", ci); s != 202 {
		t.Fatalf("a swept layer was mounted: %d", s)
	}
}

// A pusher finds an old blob with HEAD, or mounts it, and will name it in a
// manifest without uploading it. The HEAD makes the blob young, so the
// sweep's grace period covers that push too.
func TestAPushersHEADKeepsABlob(t *testing.T) {
	env, g := start(t, nil)
	ci, agent := env.Idp.CIRun(t), env.Idp.Agent(t)
	config, found, mounted, lost := randomBlob(t, 200), randomBlob(t, 1024), randomBlob(t, 1024), randomBlob(t, 1024)
	for _, b := range []blob{config, found, mounted, lost} {
		uploadBlob(t, env.URL, "qits/app", ci, b)
		age(t, blobFileOf(env, b.digest), 48*time.Hour)
		age(t, env.Data+"/oci/docker/registry/v2/repositories/qits/app/_layers/sha256/"+strings.TrimPrefix(b.digest, "sha256:")+"/link", 48*time.Hour)
	}
	// A reader's HEAD does not count; a CI run's does.
	if s := status(t, "HEAD", env.URL+"/v2/qits/app/blobs/"+lost.digest, agent); s != 200 {
		t.Fatal(s)
	}
	for _, b := range []blob{config, found} {
		if s := status(t, "HEAD", env.URL+"/v2/qits/app/blobs/"+b.digest, ci); s != 200 {
			t.Fatal(s)
		}
	}
	if s := status(t, "POST", env.URL+"/v2/qits/other/blobs/uploads/?mount="+mounted.digest+"&from=qits/app", ci); s != 201 {
		t.Fatalf("mount: %d", s)
	}
	got, err := g.Collect(t.Context(), Collection{Grace: time.Hour})
	if err != nil || len(got.Blobs) != 1 || got.Blobs[0].Digest != lost.digest {
		t.Fatalf("sweep: %s %v", dump(got), err)
	}
	if s, body := putManifest(t, env.URL, "qits/app", "1", ci, manifestOf(config, found)); s != 201 {
		t.Fatalf("the push that found its layer by HEAD: %d %s", s, body)
	}
	if s, body := putManifest(t, env.URL, "qits/other", "1", ci, manifestOf(config, mounted)); s != 400 || !strings.Contains(body, "MANIFEST_BLOB_UNKNOWN") {
		// The config was never linked into qits/other: a plain refusal.
		t.Fatalf("manifest in the other image: %d %s", s, body)
	}
}

// pushedBack is the store's driver, except that removing one of its
// directories writes a file back into it mid-way, as a blob upload or a
// link of another process does: the removal then fails as the filesystem
// driver fails, with ENOTEMPTY.
type pushedBack struct {
	storagedriver.StorageDriver
	again map[string]func() error // driver path -> writes the file back
}

func (d pushedBack) Delete(ctx context.Context, path string) error {
	again, ok := d.again[path]
	if !ok {
		return d.StorageDriver.Delete(ctx, path)
	}
	if err := d.StorageDriver.Delete(ctx, path); err != nil {
		return err
	}
	if err := again(); err != nil {
		return err
	}
	return storagedriver.Error{DriverName: "filesystem", Detail: &os.PathError{Op: "unlinkat", Path: path, Err: syscall.ENOTEMPTY}}
}

// A blob upload does not wait for the store lock. One that puts a blob, or
// a link, back while the sweep removes it does not end the sweep: the blob
// stays, with its link, and a manifest naming it goes in. A link put back
// to a removed blob stays too, and a manifest naming it is refused.
func TestASweepKeepsWhatAPushPutsBack(t *testing.T) {
	env, g := start(t, nil)
	ci := env.Idp.CIRun(t)
	back, gone := randomBlob(t, 1024), randomBlob(t, 1024)
	links := env.Data + "/oci/docker/registry/v2/repositories/qits/app/_layers/sha256/"
	for _, b := range []blob{back, gone} {
		uploadBlob(t, env.URL, "qits/app", ci, b)
		age(t, blobFileOf(env, b.digest), 48*time.Hour)
		age(t, links+strings.TrimPrefix(b.digest, "sha256:")+"/link", 48*time.Hour)
	}
	write := func(file string, raw []byte) func() error {
		return func() error {
			if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
				return err
			}
			return os.WriteFile(file, raw, 0o644)
		}
	}
	backHex, goneHex := strings.TrimPrefix(back.digest, "sha256:"), strings.TrimPrefix(gone.digest, "sha256:")
	goneLink := links + goneHex + "/link"
	g.driver = pushedBack{StorageDriver: g.driver, again: map[string]func() error{
		storeRoot + "/blobs/sha256/" + backHex[:2] + "/" + backHex:     write(blobFileOf(env, back.digest), back.raw),
		storeRoot + "/repositories/qits/app/_layers/sha256/" + goneHex: write(goneLink, []byte(gone.digest)),
	}}

	got, err := g.Collect(t.Context(), Collection{Grace: time.Hour})
	if err != nil || len(got.Blobs) != 1 || got.Blobs[0].Digest != gone.digest {
		t.Fatalf("sweep: %s %v", dump(got), err)
	}
	if !exists(blobFileOf(env, back.digest)) || !exists(links+backHex+"/link") || !exists(goneLink) {
		t.Fatal("what the push put back is gone")
	}
	config := randomBlob(t, 200)
	uploadBlob(t, env.URL, "qits/app", ci, config)
	if s, body := putManifest(t, env.URL, "qits/app", "1", ci, manifestOf(config, back)); s != 201 {
		t.Fatalf("a manifest naming the blob put back: %d %s", s, body)
	}
	if s, body := putManifest(t, env.URL, "qits/app", "2", ci, manifestOf(config, gone)); s != 400 || !strings.Contains(body, "MANIFEST_BLOB_UNKNOWN") {
		t.Fatalf("a manifest naming a removed blob whose link was put back: %d %s", s, body)
	}
}

// A tagged manifest that cannot be read no longer ends the sweep (qits-3560).
// The tag keeps it, every blob of its image stays that run, because any of
// them may be its, and another image is swept as usual. The receipt says so.
func TestSweepWorksAroundAnUnreadableTaggedManifest(t *testing.T) {
	env, g := start(t, nil)
	host, ci := hostOf(env.URL), env.Idp.CIRun(t)
	img := image(t, layer(t, 1024))
	mustPush(t, img, host+"/qits/app:1", as(ci))
	stray, elsewhere := randomBlob(t, 512), randomBlob(t, 256)
	uploadBlob(t, env.URL, "qits/app", ci, stray)
	uploadBlob(t, env.URL, "qits/other", ci, elsewhere)
	if err := os.WriteFile(blobPath(env.Data, digestOf(t, img)), []byte("not a manifest"), 0o640); err != nil {
		t.Fatal(err)
	}
	got, err := g.Collect(t.Context(), Collection{})
	if err != nil {
		t.Fatalf("a sweep over an unreadable manifest: %s %v", dump(got), err)
	}
	if !exists(blobFileOf(env, stray.digest)) || exists(blobFileOf(env, elsewhere.digest)) {
		t.Fatalf("the wrong blobs went: %s", dump(got))
	}
	if len(got.Broken) != 1 {
		t.Fatalf("broken: %s", dump(got.Broken))
	}
	b := got.Broken[0]
	if b.Name != "qits/app" || b.Digest != digestOf(t, img).String() || b.Removed || b.KeptBecause != "the tag 1 names it" || b.Problem == "" {
		t.Errorf("broken: %s", dump(b))
	}
}

// An untagged manifest whose bytes are gone cannot be served and nothing
// keeps it: the sweep removes its revision link and its row. Its image's
// blobs stay that run; the next run sweeps the ones nothing names.
func TestSweepRemovesAnUnreadableManifestNothingKeeps(t *testing.T) {
	env, g := start(t, nil)
	ci := env.Idp.CIRun(t)
	config, layer := randomBlob(t, 64), randomBlob(t, 2048)
	uploadBlob(t, env.URL, "qits/app", ci, config)
	uploadBlob(t, env.URL, "qits/app", ci, layer)
	m := manifestOf(config, layer)
	if s, body := putManifest(t, env.URL, "qits/app", m.digest, ci, m); s != 201 {
		t.Fatalf("PUT manifest: %d %s", s, body)
	}
	if _, ok := manifestRow(t, env, "app", m.digest); !ok {
		t.Fatal("no row for the pushed manifest")
	}
	if err := os.Remove(blobFileOf(env, m.digest)); err != nil {
		t.Fatal(err)
	}
	revision := env.Data + "/oci/docker/registry/v2/repositories/qits/app/_manifests/revisions/sha256/" + strings.TrimPrefix(m.digest, "sha256:")

	got, err := g.Collect(t.Context(), Collection{})
	if err != nil {
		t.Fatalf("sweep: %s %v", dump(got), err)
	}
	if len(got.Broken) != 1 || !got.Broken[0].Removed || got.Broken[0].Digest != m.digest {
		t.Fatalf("broken: %s", dump(got.Broken))
	}
	if exists(revision) {
		t.Error("the revision link stayed")
	}
	if _, ok := manifestRow(t, env, "app", m.digest); ok {
		t.Error("the manifest row stayed")
	}
	if !exists(blobFileOf(env, layer.digest)) || !exists(blobFileOf(env, config.digest)) {
		t.Fatal("the first run took a blob of the image with the broken manifest")
	}

	again, err := g.Collect(t.Context(), Collection{})
	if err != nil || len(again.Broken) != 0 {
		t.Fatalf("second sweep: %s %v", dump(again), err)
	}
	if exists(blobFileOf(env, layer.digest)) || exists(blobFileOf(env, config.digest)) {
		t.Errorf("the second run kept blobs nothing names: %s", dump(again))
	}
	if r, err := g.Repair(t.Context()); err != nil || r.Changed() {
		t.Errorf("repair after the sweep: %+v %v", r, err)
	}
}

// A pin of its digest keeps an unreadable manifest that nothing else keeps.
func TestSweepKeepsAPinnedUnreadableManifest(t *testing.T) {
	env, g := start(t, nil)
	ci := env.Idp.CIRun(t)
	config := randomBlob(t, 64)
	uploadBlob(t, env.URL, "qits/app", ci, config)
	m := manifestOf(config)
	if s, body := putManifest(t, env.URL, "qits/app", m.digest, ci, m); s != 201 {
		t.Fatalf("PUT manifest: %d %s", s, body)
	}
	if err := os.WriteFile(blobFileOf(env, m.digest), []byte("{"), 0o640); err != nil {
		t.Fatal(err)
	}
	got, err := g.Collect(t.Context(), Collection{KeepBlobs: []string{m.digest}})
	if err != nil || len(got.Broken) != 1 || got.Broken[0].Removed || got.Broken[0].KeptBecause != "a pin names its digest" {
		t.Fatalf("sweep: %s %v", dump(got), err)
	}
	if !exists(blobFileOf(env, config.digest)) {
		t.Error("a blob of the image went")
	}
}

// One collection at a time, across processes: the second one is told so.
func TestCollectIsBusy(t *testing.T) {
	env, g := start(t, nil)
	release, ok, err := app.Lock(t.Context(), env.Pool, "oci:collect")
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	if _, err := g.Collect(t.Context(), Collection{}); !errors.Is(err, ErrBusy) {
		t.Fatalf("a second collection: %v", err)
	}
	release()
	if _, err := g.Collect(t.Context(), Collection{}); err != nil {
		t.Fatal(err)
	}
}

// The repair makes the rows match the store.
func TestRepair(t *testing.T) {
	env, g := start(t, nil)
	host, ci := hostOf(env.URL), env.Idp.CIRun(t)
	one, two := image(t, layer(t, 1024)), image(t, layer(t, 1024))
	mustPush(t, one, host+"/qits/app:1", as(ci))
	mustPush(t, two, host+"/qits/app:2", as(ci))
	ctx := context.Background()
	q := store.New(env.Pool)
	oneDigest, twoDigest := digestOf(t, one).String(), digestOf(t, two).String()

	if r, err := g.Repair(ctx); err != nil || r.Changed() {
		t.Fatalf("nothing to repair: %+v %v", r, err)
	}
	// A process died between a file and its row; and rows that claim what
	// the store lacks.
	_, _ = q.OciDeleteManifest(ctx, store.OciDeleteManifestParams{Repository: "qits", Image: "app", Digest: oneDigest})
	_, _ = q.OciDeleteTag(ctx, store.OciDeleteTagParams{Repository: "qits", Image: "app", Tag: "1"})
	_, err := env.Pool.Exec(ctx, `update oci_tag set digest = $1 where tag = '2'`, oneDigest)
	if err != nil {
		t.Fatal(err)
	}
	_, err = env.Pool.Exec(ctx, `insert into oci_manifest (repository, image, digest, media_type, size_bytes, image_bytes, created_at, pushed_at, source)
		values ('qits', 'ghost', 'sha256:`+strings.Repeat("1", 64)+`', 'x', 1, 1, now(), now(), 'publish')`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = env.Pool.Exec(ctx, `insert into oci_tag (repository, image, tag, digest, updated_at, source) values ('qits', 'ghost', 'v', 'sha256:x', now(), 'publish')`)
	if err != nil {
		t.Fatal(err)
	}
	r, err := g.Repair(ctx)
	if err != nil || r != (Repaired{ManifestsAdded: 1, ManifestsRemoved: 1, TagsSet: 2, TagsRemoved: 1}) {
		t.Fatalf("repair: %+v %v", r, err)
	}
	m, ok := manifestRow(t, env, "app", oneDigest)
	raw, _ := one.RawManifest()
	if !ok || m.Source != SourceRepair || m.PublishedBy != nil || m.SizeBytes != int64(len(raw)) || m.MediaType != typeOCIManifest {
		t.Fatalf("the repaired manifest row: %+v", m)
	}
	if tag, _ := tagRow(t, env, "app", "2"); tag.Digest != twoDigest {
		t.Fatalf("the corrected tag row: %+v", tag)
	}
	if tag, ok := tagRow(t, env, "app", "1"); !ok || tag.Digest != oneDigest || tag.Source != SourceRepair {
		t.Fatalf("the repaired tag row: %+v", tag)
	}
	ms, _ := g.Manifests(ctx, "qits", "app")
	if len(ms) != 2 || len(ms[0].Blobs) != 3 || len(ms[1].Blobs) != 3 {
		t.Fatalf("manifests after the repair: %s", dump(ms))
	}
	if r, err := g.Repair(ctx); err != nil || r.Changed() {
		t.Fatalf("a second repair: %+v %v", r, err)
	}
	// The same manifest PUT again gives the row its publisher back. (crane
	// would skip it: its HEAD finds the manifest.)
	if s, body := putManifest(t, env.URL, "qits/app", "1", ci, blobOf(raw)); s != 201 {
		t.Fatalf("PUT again: %d %s", s, body)
	}
	if m, _ := manifestRow(t, env, "app", oneDigest); m.Source != SourcePublish || m.PublishedBy == nil {
		t.Fatalf("after a second push: %+v", m)
	}
}

// Old upload sessions are purged by age; a young one stays.
func TestPurgeUploads(t *testing.T) {
	env, g := start(t, nil)
	ci := env.Idp.CIRun(t)
	if n, err := g.PurgeUploads(t.Context(), time.Hour); n != 0 || err != nil {
		t.Fatalf("an empty store: %d %v", n, err)
	}
	old := startUpload(t, env.URL, "qits/app", ci)
	young := startUpload(t, env.URL, "qits/app", ci)
	uuid := strings.Split(strings.TrimPrefix(old, "/v2/qits/app/blobs/uploads/"), "?")[0]
	started := env.Data + "/oci/docker/registry/v2/repositories/qits/app/_uploads/" + uuid + "/startedat"
	if err := os.WriteFile(started, []byte(time.Now().Add(-48*time.Hour).UTC().Format(time.RFC3339)), 0o640); err != nil {
		t.Fatal(err)
	}
	if n, err := g.PurgeUploads(t.Context(), 24*time.Hour); n != 1 || err != nil {
		t.Fatalf("purge: %d %v", n, err)
	}
	if s := status(t, "GET", env.URL+old, ci); s != 404 {
		t.Fatalf("the old session: %d", s)
	}
	if s := status(t, "GET", env.URL+young, ci); s != 204 {
		t.Fatalf("the young session: %d", s)
	}
}
