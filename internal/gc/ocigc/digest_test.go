package ocigc

import (
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/pins"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/settings"
)

// qits-5448: an image a container uses by digest stays and pulls by digest, whether or not a tag names
// it: with its config and layers, and an index with its children. Once nothing uses it, it goes.
func TestADigestInUseKeepsItsImageWhenTheTagsAreGone(t *testing.T) {
	w := start(t)
	lease := w.push("app", "2026.801.1") // a container started by digest; its release dies
	moved := w.push("app", "latest")     // the tag names another image by now
	w.push("app", "latest")
	w.push("app", "2026.802.1")
	w.push("app", "2026.803.1")
	unused := w.pushUntagged("app")
	index, children := w.pushIndex("multi", shaA)
	other, otherChildren := w.pushIndex("multi", shaB) // used by the digest of one platform only
	w.push("multi", "2026.900.1")
	// The same bytes under another name: that name is not in use.
	w.pushAs(lease, "copy", shaA)
	w.push("copy", "2026.900.1")

	p := pins.None()
	for _, d := range []string{
		"qits/app@" + digestOf(t, lease), "qits/app@" + digestOf(t, moved),
		"qits/multi@" + digestOf(t, index), "qits/multi@" + digestOf(t, otherChildren[0]),
		"qits/app@" + digestOf(t, newImage(t, 10)), "qits/nobody@" + digestOf(t, lease), // the registry has neither
	} {
		p.DigestsInUse.Add(d)
	}
	var last run
	sweep := func() {
		for range 3 {
			w.age(month)
			last = w.plan(p)
			if applied := w.delete(last, settings.DefaultGrace); len(applied.Errors) != 0 || applied.StillReferenced != 0 {
				t.Fatalf("applied = %+v", applied)
			}
		}
	}
	sweep()

	if _, there := w.tagRow("app", "2026.801.1"); there {
		t.Error("the dead tag stayed: a digest keeps no tag")
	}
	for _, id := range []string{
		"app@" + digestOf(t, lease), "app@" + digestOf(t, moved), "multi@" + digestOf(t, index),
		"multi@" + digestOf(t, children[0]), "multi@" + digestOf(t, children[1]), "multi@" + digestOf(t, otherChildren[0]),
	} {
		if rule, dead := ruleOf(last.plan, id); dead || rule != pins.ByDigestInUse {
			t.Errorf("%s: rule = %q, dead = %v", id, rule, dead)
		}
		if !w.pulls(id) {
			t.Errorf("%s does not pull", id)
		}
	}
	for _, id := range []string{
		"app@" + digestOf(t, unused), "multi@" + digestOf(t, other), "multi@" + digestOf(t, otherChildren[1]), "copy@" + digestOf(t, lease),
	} {
		if w.pulls(id) {
			t.Errorf("%s stayed", id)
		}
	}

	// The containers are gone.
	p.DigestsInUse = pins.Set{}
	sweep()
	for _, id := range []string{"app@" + digestOf(t, lease), "app@" + digestOf(t, moved), "multi@" + digestOf(t, index), "multi@" + digestOf(t, children[0])} {
		if w.pulls(id) {
			t.Errorf("%s stayed after its last container went", id)
		}
	}
}
