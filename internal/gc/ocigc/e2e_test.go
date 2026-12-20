package ocigc

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/pins"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/settings"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/oci"
)

const month = 30 * 24 * time.Hour

// The whole life of dead images over three runs, proved in distribution's
// store on disk and in the rows.
//
// Run 1 removes the dead tags, the manifest nothing ever tagged and the
// blob no manifest names. Run 2 removes the manifests that run 1 left
// untagged, an index together with its children, and their blobs. Run 3
// finds nothing.
func TestThreeRuns(t *testing.T) {
	w := start(t)
	ctx := context.Background()

	// app: three releases (the oldest dies), a sha tag (dies).
	oldest := w.push("app", "2026.801.1")
	middle := w.push("app", "2026.802.1")
	newest := w.push("app", "2026.803.1")
	// The sha tag shares a layer with the newest release.
	newestLayers, _ := newest.Layers()
	sha := w.pushWithLayer("app", shaA, newestLayers[0])
	// A manifest pushed by digest and never tagged.
	untagged := w.pushUntagged("app")
	// multi: a dead tag on a two-platform index, and a release on another.
	deadIndex, deadChildren := w.pushIndex("multi", shaB)
	keptIndex, keptChildren := w.pushIndex("multi", "2026.900.1")
	// A blob no manifest names.
	loose := w.uploadBlob("app")

	w.age(month)
	p := pins.None()

	untaggedID := "app@" + digestOf(t, untagged)

	// Run 1.
	r := w.plan(p)
	wantDead := sorted("app:2026.801.1", "app:"+shaA, untaggedID, "multi:"+shaB)
	if !equal(deadOf(r.plan), wantDead) {
		t.Fatalf("run 1: dead = %v, want %v", deadOf(r.plan), wantDead)
	}
	// The plan frees only the untagged manifest's blobs: the dead tags'
	// manifests stay, so their blobs stay.
	if got := ids(r.plan.Figures("", nil).Sweepable); !equal(got, sorted(blobsOf(t, untagged)...)) {
		t.Fatalf("run 1: sweepable = %v", got)
	}
	applied := w.delete(r, settings.DefaultGrace)
	// Tags first, then manifests, each in plan order.
	if !equal(named(applied.Deleted), []string{"app:2026.801.1", "app:" + shaA, "multi:" + shaB, untaggedID}) {
		t.Fatalf("run 1: deleted = %v", named(applied.Deleted))
	}
	if len(applied.Withheld)+len(applied.Errors) != 0 {
		t.Fatalf("run 1: withheld %v, errors %v", applied.Withheld, applied.Errors)
	}
	if want := sorted(append(blobsOf(t, untagged), loose)...); !equal(freedIDs(applied), want) {
		t.Fatalf("run 1: freed = %v, want %v", freedIDs(applied), want)
	}
	// Rows and disk: the tags are gone, their manifests are not.
	for _, tag := range []struct{ image, tag string }{{"app", "2026.801.1"}, {"app", shaA}, {"multi", shaB}} {
		if _, ok := w.tagRow(tag.image, tag.tag); ok || w.tagOnDisk(tag.image, tag.tag) {
			t.Fatalf("run 1: %s:%s is still there", tag.image, tag.tag)
		}
	}
	for _, m := range []struct{ image, digest string }{
		{"app", digestOf(t, oldest)}, {"app", digestOf(t, sha)}, {"multi", digestOf(t, deadIndex)},
		{"multi", digestOf(t, deadChildren[0])}, {"multi", digestOf(t, deadChildren[1])},
	} {
		if !w.manifestRow(m.image, m.digest) || !w.revisionLinked(m.image, m.digest) || !w.onDisk(m.digest) {
			t.Fatalf("run 1: the manifest %s went in the run that removed its tag", m.digest)
		}
	}
	for _, blob := range append(blobsOf(t, oldest), blobsOf(t, sha)...) {
		if !w.onDisk(blob) {
			t.Fatalf("run 1: %s left the volume", blob)
		}
	}
	if w.manifestRow("app", digestOf(t, untagged)) || w.revisionLinked("app", digestOf(t, untagged)) {
		t.Fatal("run 1: the untagged manifest stayed")
	}
	for _, blob := range append(blobsOf(t, untagged), loose) {
		if w.onDisk(blob) {
			t.Fatalf("run 1: %s stayed on the volume", blob)
		}
	}
	// A removed tag no longer pulls; its manifest still does, by digest.
	if w.pulls("app:2026.801.1") || !w.pulls("app@"+digestOf(t, oldest)) {
		t.Fatal("run 1: what pulls is wrong")
	}

	// Run 2: the manifests that lost their tag, the index and its children.
	r = w.plan(p)
	wantDead = sorted("app@"+digestOf(t, oldest), "app@"+digestOf(t, sha),
		"multi@"+digestOf(t, deadIndex), "multi@"+digestOf(t, deadChildren[0]), "multi@"+digestOf(t, deadChildren[1]))
	if !equal(deadOf(r.plan), wantDead) {
		t.Fatalf("run 2: dead = %v, want %v", deadOf(r.plan), wantDead)
	}
	applied = w.delete(r, settings.DefaultGrace)
	if !equal(named(applied.Deleted), wantDead) || len(applied.Withheld)+len(applied.Errors) != 0 || applied.StillReferenced != 0 {
		t.Fatalf("run 2: %+v", applied)
	}
	// Freed: everything of the dead images, but not the layer the sha
	// image shares with the newest release.
	var gone []string
	gone = append(gone, blobsOf(t, oldest)...)
	for _, blob := range blobsOf(t, sha) {
		if blob != digestOf(t, newestLayers[0]) {
			gone = append(gone, blob)
		}
	}
	gone = append(gone, digestOf(t, deadIndex))
	gone = append(gone, blobsOf(t, deadChildren[0])...)
	gone = append(gone, blobsOf(t, deadChildren[1])...)
	if !equal(freedIDs(applied), sorted(gone...)) {
		t.Fatalf("run 2: freed = %v, want %v", freedIDs(applied), sorted(gone...))
	}
	for _, blob := range gone {
		if w.onDisk(blob) {
			t.Fatalf("run 2: %s stayed on the volume", blob)
		}
	}
	for _, m := range wantDead {
		image, digest, _ := strings.Cut(m, "@")
		if w.manifestRow(image, digest) || w.revisionLinked(image, digest) {
			t.Fatalf("run 2: %s stayed", m)
		}
	}

	// Run 3: nothing is left to do.
	r = w.plan(p)
	if len(r.plan.Dead) != 0 {
		t.Fatalf("run 3: dead = %v", deadOf(r.plan))
	}
	applied = w.delete(r, settings.DefaultGrace)
	if len(applied.Deleted)+len(applied.Withheld)+len(applied.Errors)+len(applied.Freed) != 0 {
		t.Fatalf("run 3: %+v", applied)
	}

	// What stayed: every kept image pulls whole, by a reader.
	for _, ref := range []string{"app:2026.802.1", "app:2026.803.1",
		"multi@" + digestOf(t, keptChildren[0]), "multi@" + digestOf(t, keptChildren[1])} {
		if !w.pulls(ref) {
			t.Fatalf("%s does not pull after three runs", ref)
		}
	}
	for _, blob := range append(append(blobsOf(t, middle), blobsOf(t, newest)...), digestOf(t, keptIndex)) {
		if !w.onDisk(blob) {
			t.Fatalf("%s left the volume", blob)
		}
	}
	kept := sorted("app:2026.802.1", "app:2026.803.1", "multi:2026.900.1")
	if !equal(named(r.plan.Kept), kept) {
		t.Fatalf("kept = %v, want %v", named(r.plan.Kept), kept)
	}
	// The rows and the store agree.
	if repaired, err := w.g.Repair(ctx); err != nil || repaired.Changed() {
		t.Fatalf("repair after three runs: %+v %v", repaired, err)
	}
}

func ids(blobs []engine.Blob) []string {
	out := []string{}
	for _, b := range blobs {
		out = append(out, "sha256:"+b.ID)
	}
	return out
}

// An index that is withheld keeps its children: the store refuses a child
// that an index of the image still names. They go in the run that removes
// the index. This is where the Go store is more careful than the Java
// service, which removed the child rows.
func TestAWithheldIndexKeepsItsChildren(t *testing.T) {
	w := start(t)
	idx, children := w.pushIndex("multi", shaA)
	w.age(month)
	w.delete(w.plan(pins.None()), settings.DefaultGrace) // run 1: the tag

	// The index was pushed again a moment ago (a push in flight).
	w.exec(`update oci_manifest set pushed_at = now() where digest = $1`, digestOf(t, idx))
	r := w.plan(pins.None())
	if len(r.plan.Dead) != 3 {
		t.Fatalf("dead: %v", deadOf(r.plan))
	}
	applied := w.delete(r, settings.DefaultGrace)
	if len(applied.Deleted) != 0 || !equal(named(applied.Withheld), []string{"multi@" + digestOf(t, idx)}) || applied.StillReferenced != 2 || len(applied.Errors) != 0 {
		t.Fatalf("with a young index: %+v", applied)
	}
	for _, child := range children {
		for _, blob := range blobsOf(t, child) {
			if !w.onDisk(blob) {
				t.Fatalf("%s of a child left the volume while its index stays", blob)
			}
		}
	}
	if !w.pulls("multi@" + digestOf(t, children[0])) {
		t.Fatal("a child of a withheld index does not pull")
	}

	w.age(month)
	applied = w.delete(w.plan(pins.None()), settings.DefaultGrace)
	if len(applied.Deleted) != 3 || len(applied.Freed) != 7 {
		t.Fatalf("the run after: %+v", applied)
	}
}

// A push that is younger than the grace period is withheld whole, whatever
// the plan says: no pin can name it yet.
func TestAYoungPushIsWithheld(t *testing.T) {
	w := start(t)
	tagged := w.push("app", shaA)
	untagged := w.pushUntagged("app")
	loose := w.uploadBlob("app")

	r := w.plan(pins.None())
	untaggedID := "app@" + digestOf(t, untagged)
	if !equal(deadOf(r.plan), sorted("app:"+shaA, untaggedID)) {
		t.Fatalf("dead: %v", deadOf(r.plan))
	}
	// The dry run withholds the same blobs.
	grace := engine.GraceAt(time.Now(), settings.DefaultGrace)
	if f := r.plan.Figures("", &grace); len(f.Sweepable) != 0 || len(f.Withheld) != 3 {
		t.Fatalf("figures: %+v", f)
	}
	applied := w.delete(r, settings.DefaultGrace)
	if len(applied.Deleted)+len(applied.Errors)+len(applied.Freed) != 0 || !equal(named(applied.Withheld), []string{"app:" + shaA, untaggedID}) {
		t.Fatalf("applied: %+v", applied)
	}
	if _, ok := w.tagRow("app", shaA); !ok || !w.manifestRow("app", digestOf(t, untagged)) {
		t.Fatal("a young row is gone")
	}
	for _, blob := range append(append(blobsOf(t, tagged), blobsOf(t, untagged)...), loose) {
		if !w.onDisk(blob) {
			t.Fatalf("the young blob %s was swept", blob)
		}
	}
	if !w.pulls("app:" + shaA) {
		t.Fatal("the young image does not pull")
	}

	// Only the tag row is young (a tag pushed onto a manifest the store
	// had): still withheld (qits-1732).
	w.age(month)
	w.exec(`update oci_tag set updated_at = now()`)
	applied = w.delete(w.plan(pins.None()), settings.DefaultGrace)
	if !equal(named(applied.Withheld), []string{"app:" + shaA}) || !equal(named(applied.Deleted), []string{untaggedID}) {
		t.Fatalf("with a young tag row: %+v", applied)
	}
}

// Re-pushing the same manifest digest under a newer tag refreshes
// oci_manifest.pushed_at, which must not withhold older tags pointing to that
// digest: removing a tag never deletes its manifest or blobs.
func TestRepushedManifestDoesNotWithholdOldTags(t *testing.T) {
	w := start(t)
	img := newImage(w.t, 600)
	for _, tag := range []string{"2026.801.1", "2026.802.1", "2026.803.1"} {
		w.pushAs(img, "base", tag)
	}
	w.age(month)
	w.pushAs(img, "base", "2026.804.1")

	r := w.plan(pins.None())
	wantDead := sorted("base:2026.801.1", "base:2026.802.1")
	if !equal(deadOf(r.plan), wantDead) {
		t.Fatalf("dead = %v, want %v", deadOf(r.plan), wantDead)
	}
	applied := w.delete(r, settings.DefaultGrace)
	if !equal(named(applied.Deleted), wantDead) || len(applied.Withheld) != 0 || len(applied.Errors) != 0 {
		t.Fatalf("applied: %+v", applied)
	}
	for _, ref := range []string{"base:2026.803.1", "base:2026.804.1"} {
		if !w.pulls(ref) {
			t.Fatalf("%s does not pull", ref)
		}
	}
}

// A tag that was pushed again between the plan and the delete names
// another image than the plan judged. It is kept, also with no grace
// period at all.
func TestATagMovedBetweenPlanAndDeleteIsKept(t *testing.T) {
	w := start(t)
	w.push("app", shaA)
	w.push("app", shaB)
	w.age(month)
	r := w.plan(pins.None())
	if !equal(deadOf(r.plan), []string{"app:" + shaA, "app:" + shaB}) {
		t.Fatalf("dead: %v", deadOf(r.plan))
	}

	moved := w.push("app", shaA)
	w.age(month) // so only the digest tells the two pushes apart

	applied := w.delete(r, 0)
	if !equal(named(applied.Deleted), []string{"app:" + shaB}) || !equal(named(applied.Withheld), []string{"app:" + shaA}) || len(applied.Errors) != 0 {
		t.Fatalf("applied: %+v", applied)
	}
	row, ok := w.tagRow("app", shaA)
	if !ok || row.Digest != digestOf(t, moved) || !w.pulls("app:"+shaA) {
		t.Fatalf("the moved tag: %+v %v", row, ok)
	}
}

// The store's own guard (Collection.TagDigests), for a push that lands
// after the adapter read the rows again: under the store lock a tag goes
// only if it still names the digest the caller saw and its row is old.
func TestCollectGuardsATag(t *testing.T) {
	w := start(t)
	ctx := context.Background()
	first := w.push("app", "moved")
	second := w.push("app", "moved") // the tag names the second image now
	young := w.push("app", "young")
	old := w.push("app", "old")
	w.age(month)
	w.exec(`update oci_tag set updated_at = now() where tag = 'young'`)

	refs := []oci.TagRef{{Repository: "qits", Image: "app", Tag: "moved"}, {Repository: "qits", Image: "app", Tag: "young"},
		{Repository: "qits", Image: "app", Tag: "old"}, {Repository: "qits", Image: "app", Tag: "absent"}}
	got, err := w.g.Collect(ctx, oci.Collection{
		Tags:  refs,
		Grace: time.Hour,
		TagDigests: map[oci.TagRef]string{
			refs[0]: digestOf(t, first), refs[1]: digestOf(t, young), refs[2]: digestOf(t, old), refs[3]: digestOf(t, old),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Tags) != 1 || got.Tags[0] != refs[2] {
		t.Fatalf("removed: %+v", got.Tags)
	}
	reasons := map[string]string{}
	for _, k := range got.Kept {
		reasons[k.Tag.Tag] = k.Reason
	}
	if reasons["moved"] != oci.KeptTagMoved || reasons["young"] != oci.KeptTagYoung || reasons["absent"] != "no such tag in the store" || len(reasons) != 3 {
		t.Fatalf("kept: %v", reasons)
	}
	if row, ok := w.tagRow("app", "moved"); !ok || row.Digest != digestOf(t, second) || !w.tagOnDisk("app", "moved") {
		t.Fatal("the moved tag is gone")
	}
	if _, ok := w.tagRow("app", "young"); !ok || !w.tagOnDisk("app", "young") {
		t.Fatal("the young tag is gone")
	}
	if _, ok := w.tagRow("app", "old"); ok || w.tagOnDisk("app", "old") {
		t.Fatal("the old tag stayed")
	}
	// A tag with no entry goes whatever it names, as before.
	got, err = w.g.Collect(ctx, oci.Collection{Tags: refs[:2], Grace: time.Hour})
	if err != nil || len(got.Tags) != 2 {
		t.Fatalf("unguarded: %+v %v", got, err)
	}
}

// Collection.KeepBlobs: the sweep leaves a blob that no manifest names
// when the caller names its digest.
func TestCollectKeepsNamedBlobs(t *testing.T) {
	w := start(t)
	ctx := context.Background()
	pinned, loose := w.uploadBlob("app"), w.uploadBlob("app")
	w.age(month)

	got, err := w.g.Collect(ctx, oci.Collection{Grace: time.Hour, KeepBlobs: []string{pinned, "not a digest"}})
	if err != nil || len(got.Blobs) != 1 || got.Blobs[0].Digest != loose {
		t.Fatalf("sweep: %+v %v", got, err)
	}
	if !w.onDisk(pinned) || w.onDisk(loose) {
		t.Fatal("the wrong blob left the volume")
	}
	// Without the name it goes: the field is what kept it.
	got, err = w.g.Collect(ctx, oci.Collection{Grace: time.Hour})
	if err != nil || len(got.Blobs) != 1 || got.Blobs[0].Digest != pinned {
		t.Fatalf("second sweep: %+v %v", got, err)
	}
}

// Identities that are gone when the delete runs are error lines in Java's
// words, and the other identities still go.
func TestVanishedIdentitiesAreErrorLines(t *testing.T) {
	w := start(t)
	ctx := context.Background()
	w.push("app", shaA)
	w.push("app", shaB)
	gone := w.pushUntagged("app")
	retagged := w.pushUntagged("app")
	w.age(month)
	r := w.plan(pins.None())
	goneID, retaggedID := "app@"+digestOf(t, gone), "app@"+digestOf(t, retagged)
	if len(r.plan.Dead) != 4 {
		t.Fatalf("dead: %v", deadOf(r.plan))
	}

	// Someone else removes a tag and a manifest (a purge), and a tag is
	// pushed onto the other untagged manifest.
	_, err := w.g.Collect(ctx, oci.Collection{
		Tags:      []oci.TagRef{{Repository: "qits", Image: "app", Tag: shaA}},
		Manifests: []oci.ManifestRef{{Repository: "qits", Image: "app", Digest: digestOf(t, gone)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	w.pushAs(retagged, "app", "v9")
	w.age(month)

	applied := w.delete(r, settings.DefaultGrace)
	wantErrors := []string{
		"app:" + shaA + ": no such tag row — the store moved since planning",
		goneID + ": no such manifest " + goneID + " to collect — the store moved since the plan was computed",
		retaggedID + ": refusing to collect " + retaggedID + " — the v9 tag still names it, and a tag whose manifest row is gone is a broken coordinate to every client",
	}
	// Tags first, then manifests in plan order (by digest).
	if goneID > retaggedID {
		wantErrors[1], wantErrors[2] = wantErrors[2], wantErrors[1]
	}
	if !equal(applied.Errors, wantErrors) {
		t.Fatalf("errors:\n%s\nwant:\n%s", strings.Join(applied.Errors, "\n"), strings.Join(wantErrors, "\n"))
	}
	if applied.AlreadyGone != 2 || !equal(named(applied.Deleted), []string{"app:" + shaB}) || len(applied.Withheld) != 0 {
		t.Fatalf("applied: %+v", applied)
	}
	if !w.pulls("app:v9") {
		t.Fatal("the image that got a tag does not pull")
	}
}

// A tag row whose tag the store lacks: the store reports it and the
// adapter writes Java's sentence of the collect call.
func TestATagTheStoreLacksIsAnErrorLine(t *testing.T) {
	w := start(t)
	w.push("app", shaB)
	w.age(month)
	w.exec(`insert into oci_tag (repository, image, tag, digest, updated_at, source) select repository, image, 'ghost', digest, updated_at, source from oci_tag`)
	applied := w.delete(w.plan(pins.None()), settings.DefaultGrace)
	want := "app:ghost: no such tag app:ghost to collect — the store moved since the plan was computed"
	if !equal(applied.Errors, []string{want}) || applied.AlreadyGone != 1 || !equal(named(applied.Deleted), []string{"app:" + shaB}) {
		t.Fatalf("applied: %+v", applied)
	}
}

// One collection at a time, in either process: a busy store is an error of
// the whole delete, and nothing is removed.
func TestABusyStoreIsAnError(t *testing.T) {
	w := start(t)
	w.push("app", shaA)
	w.age(month)
	r := w.plan(pins.None())
	release, ok, err := app.Lock(context.Background(), w.env.Pool, "oci:collect")
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	defer release()
	applied, err := r.a.Delete(context.Background(), r.plan, engine.GraceAt(time.Now(), settings.DefaultGrace))
	if !errors.Is(err, oci.ErrBusy) || len(applied.Deleted) != 0 {
		t.Fatalf("busy: %+v %v", applied, err)
	}
	if _, ok := w.tagRow("app", shaA); !ok {
		t.Fatal("a tag went although the store was busy")
	}
}

// Delete sweeps blobs, and the sweep must know the digests the pins name.
// An adapter that saw no pins, or incomplete ones, removes nothing.
func TestDeleteRefusesWithoutCompletePins(t *testing.T) {
	w := start(t)
	ctx := context.Background()
	w.push("app", shaA)
	loose := w.uploadBlob("app")
	w.age(month)
	r := w.plan(pins.None())
	grace := engine.GraceAt(time.Now(), settings.DefaultGrace)

	fresh := New(w.env.Deps, settings.Defaults("example.test"))
	if _, err := fresh.Delete(ctx, r.plan, grace); !errors.Is(err, ErrNoPins) {
		t.Fatalf("no pins: %v", err)
	}
	broken := pins.None()
	broken.Failures = append(broken.Failures, "qits-platform-deployments deployment pins: unreachable")
	if _, err := fresh.PinnedBy(ctx, nil, broken); err != nil {
		t.Fatal(err)
	}
	if _, err := fresh.Delete(ctx, r.plan, grace); !errors.Is(err, ErrNoPins) {
		t.Fatalf("incomplete pins: %v", err)
	}
	if _, ok := w.tagRow("app", shaA); !ok || !w.onDisk(loose) {
		t.Fatal("something was removed without pins")
	}
}

// BY_CALVER and byAge.
func TestOrder(t *testing.T) {
	for _, c := range []struct {
		left, right string
		want        int
	}{
		{"2026.801.85447", "2026.801.85448", -1},
		{"2026.1201.5", "2026.802.10", 1}, // a text comparison gets this wrong
		{"2026.801.85448", "2026.801.85448", 0},
		{"2026.801.085448", "2026.801.85448", 0}, // numbers, not texts
		{"2027.1.1", "2026.1231.999999", 1},
		{"2026.801.99999999999999999999999", "2026.801.1", 1}, // no overflow
		{shaA, "2026.801.1", -1},                              // no calver sorts below every calver
		{"2026.801.1", "latest", 1},
		{shaA, shaB, -1}, // two texts compare as texts
		{"v2", "v10", 1},
		{"12026.801.1", "2026.801.1", -1}, // five digits: no calver
	} {
		if got := compareCalver(c.left, c.right); got != c.want {
			t.Errorf("compareCalver(%q, %q) = %d, want %d", c.left, c.right, got, c.want)
		}
		if got := compareCalver(c.right, c.left); got != -c.want {
			t.Errorf("compareCalver(%q, %q) = %d, want %d", c.right, c.left, got, -c.want)
		}
	}
	a := New(nil, settings.Settings{})
	x, y := engine.Candidate{Identity: "app:2026.801.1"}, engine.Candidate{Identity: "app:2026.1201.5"}
	if !a.Less(x, y) || a.Less(y, x) || a.Less(x, x) {
		t.Error("Less does not order by calver")
	}
	// A tie on the tag is broken by the identity.
	x, y = engine.Candidate{Identity: "a:2026.801.1"}, engine.Candidate{Identity: "b:2026.801.1"}
	if !a.Less(x, y) || a.Less(y, x) {
		t.Error("Less does not break a tie by identity")
	}
	for tag, released := range map[string]bool{
		"2026.801.85448": true, "2026.1201.5": true, "2026.903.090000": true,
		"latest": false, shaA: false, "v1.2.3": false, "2026.801": false, "2026.12345.1": false, "2026.801.1-rc": false,
	} {
		if calver.MatchString(tag) != released {
			t.Errorf("released(%q) = %v", tag, !released)
		}
	}
}

// The facts of an identity, as the Java adapter states them.
func TestEnumerateFacts(t *testing.T) {
	w := start(t)
	ctx := context.Background()
	tagged := w.push("team/app", "2026.801.1")
	untagged := w.pushUntagged("team/app")
	w.exec(`update oci_tag set updated_at = '2026-01-10T00:00:00Z', accessed_at = '2026-03-01T00:00:00Z'`)
	w.exec(`update oci_manifest set created_at = '2026-02-01T00:00:00Z', pushed_at = '2026-02-05T00:00:00Z', accessed_at = '2026-01-01T00:00:00Z'`)
	// A tag whose manifest has no row holds no blobs.
	w.exec(`insert into oci_tag (repository, image, tag, digest, updated_at, source) values ('qits', 'team/app', 'ghost', 'sha256:' || repeat('0', 64), '2026-01-10T00:00:00Z', 'publish')`)

	a := New(w.env.Deps, settings.Defaults("example.test"))
	candidates, err := a.Enumerate(ctx)
	if err != nil || len(candidates) != 3 {
		t.Fatalf("candidates: %+v %v", candidates, err)
	}
	day := func(s string) time.Time { d, _ := time.Parse(time.RFC3339, s); return d }
	by := map[string]engine.Candidate{}
	for _, c := range candidates {
		by[c.Identity] = c
		if c.Repository != "qits" || c.Group != "qits/team/app" {
			t.Errorf("%s: repository %q, group %q", c.Identity, c.Repository, c.Group)
		}
	}
	tag := by["team/app:2026.801.1"]
	// lastAccessAt: the later of updated_at and accessed_at. stampedAt:
	// the later of the tag's updated_at and the manifest's created_at.
	if !tag.Released || !tag.LastAccessAt.Equal(day("2026-03-01T00:00:00Z")) || !tag.StampedAt.Equal(day("2026-02-01T00:00:00Z")) {
		t.Errorf("the tag: %+v", tag)
	}
	if !equal(ids(tag.Blobs), sorted(blobsOf(t, tagged)...)) {
		t.Errorf("the tag's blobs: %v", ids(tag.Blobs))
	}
	for _, b := range tag.Blobs {
		// The manifest's own bytes carry pushed_at; a config or a layer
		// has no stamp in the rows.
		isManifest := "sha256:"+b.ID == digestOf(t, tagged)
		if isManifest != b.StoredAt.Equal(day("2026-02-05T00:00:00Z")) || (!isManifest && !b.StoredAt.IsZero()) || b.Key != "oci:"+b.ID || b.Size <= 0 {
			t.Errorf("blob %+v (manifest: %v)", b, isManifest)
		}
	}
	m := by["team/app@"+digestOf(t, untagged)]
	// A read before the push does not count: created_at is the first access.
	if m.Released || !m.LastAccessAt.Equal(day("2026-02-01T00:00:00Z")) || !m.StampedAt.Equal(day("2026-02-01T00:00:00Z")) || len(m.Blobs) != 3 {
		t.Errorf("the untagged manifest: %+v", m)
	}
	ghost := by["team/app:ghost"]
	if ghost.Released || len(ghost.Blobs) != 0 || !ghost.StampedAt.Equal(day("2026-01-10T00:00:00Z")) || !ghost.LastAccessAt.Equal(day("2026-01-10T00:00:00Z")) {
		t.Errorf("the tag with no manifest row: %+v", ghost)
	}
	// Held: what the tagged manifest reaches, and nothing of the untagged one.
	held, err := a.Held(ctx)
	if err != nil || len(held) != 3 {
		t.Fatalf("held: %v %v", held, err)
	}
	for _, blob := range blobsOf(t, tagged) {
		if _, ok := held["oci:"+strings.TrimPrefix(blob, "sha256:")]; !ok {
			t.Errorf("%s is not held", blob)
		}
	}
	// A manifest identity is never kept by a coordinate.
	pinned, _ := a.PinnedBy(ctx, candidates, cdPins("team/app", "2026.801.1"))
	if pinned(m) != "" || pinned(tag) != pins.ByCD {
		t.Errorf("pinned: %q %q", pinned(m), pinned(tag))
	}
}
