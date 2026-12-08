package oci

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

// Two images share a layer. One image is collected: its own layer, config
// and manifest leave the volume, the shared layer stays, the other image
// still pulls, and the collected one can be pushed again.
func TestCollectSharedLayer(t *testing.T) {
	env, g := start(t, nil, nil)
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
	env, g := start(t, nil, nil)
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
	env, g := start(t, nil, nil)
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
	env, g := start(t, nil, nil)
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
	env, g := start(t, nil, nil)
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

// A manifest that cannot be read ends the sweep before anything is
// removed: its layers could not be marked.
func TestSweepFailsClosed(t *testing.T) {
	env, g := start(t, nil, nil)
	host, ci := hostOf(env.URL), env.Idp.CIRun(t)
	img := image(t, layer(t, 1024))
	mustPush(t, img, host+"/qits/app:1", as(ci))
	stray := randomBlob(t, 512)
	uploadBlob(t, env.URL, "qits/app", ci, stray)
	if err := os.WriteFile(blobPath(env.Data, digestOf(t, img)), []byte("not a manifest"), 0o640); err != nil {
		t.Fatal(err)
	}
	got, err := g.Collect(t.Context(), Collection{})
	if err == nil || len(got.Blobs) != 0 || !exists(blobFileOf(env, stray.digest)) {
		t.Fatalf("a sweep over an unreadable manifest: %s %v", dump(got), err)
	}
}

// One collection at a time, across processes: the second one is told so.
func TestCollectIsBusy(t *testing.T) {
	env, g := start(t, nil, nil)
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
	env, g := start(t, nil, nil)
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
	env, g := start(t, nil, nil)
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
