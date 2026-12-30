package pins

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

const nodeContent = "sha256:c72a09fad6e69c2220e61bb2c087722adfc090110961c6a47712221aaf702cce"

const nodeImagesDoc = `{"generatedAt":"2026-12-30T04:00:00Z","nodes":[{"name":"laptop"}],
  "pins":[{"image":"qits/workspace","version":"2026.1230.15752"},{"image":"qits/workspace","version":"2026.1230.15752"}],"digests":["` + nodeContent + `"]}`

func readNodeImages(t *testing.T, runnerImages, nodeImages string) *Pins {
	t.Helper()
	d := answering().supplied()
	d.RunnerImages, d.NodeImages = nil, nil
	if runnerImages != "" {
		d.RunnerImages = json.RawMessage(runnerImages)
	}
	if nodeImages != "" {
		d.NodeImages = json.RawMessage(nodeImages)
	}
	return reader([5]string{closed, closed, closed, closed, closed}).Read(context.Background(), d)
}

// qits-5958: the images of the nodes are enough without the runner images, and with both, both count.
func TestTheImagesOfTheNodesReplaceTheRunnerImages(t *testing.T) {
	alone := readNodeImages(t, "", nodeImagesDoc)
	equal(t, "failures", alone.Failures, []string{})
	equal(t, "sources", len(alone.Sources), 5)
	for _, s := range alone.Sources {
		if strings.Contains(s.Source, "qits-system") {
			t.Errorf("qits-system is a source: %+v", s)
		}
	}
	s := source(t, alone, "supplied: nodes-control")
	equal(t, "outcome", s.Outcome, "1 images by tag and 1 by digest — what the nodes have or are to run")
	equal(t, "keeps", s.Keeps, []string{"qits/workspace:2026.1230.15752", nodeContent})
	equal(t, "a tag", alone.PinsNodeImage("qits/workspace", "2026.1230.15752"), ByNodeImage)
	equal(t, "another tag", alone.PinsNodeImage("qits/workspace", "2026.1230.1"), "")
	equal(t, "a digest", alone.PinsNodeDigest(nodeContent), ByNodeImage)
	equal(t, "no digest", alone.PinsNodeDigest(""), "")

	both := readNodeImages(t, runnerImagesDoc, nodeImagesDoc)
	equal(t, "both: failures", both.Failures, []string{})
	equal(t, "both: sources", len(both.Sources), 6)
	equal(t, "both: the runner", both.PinsRunnerImage("qits/qits-system-runner-go", "2026.1222.191349"), ByRunnerImage)
	equal(t, "both: the node", both.PinsNodeImage("qits/workspace", "2026.1230.15752"), ByNodeImage)
}

// Nothing is deleted when neither list came, or when one that came cannot be read.
func TestUnreadableImagesOfTheNodesStopTheRun(t *testing.T) {
	neither := readNodeImages(t, "", "")
	equal(t, "neither", neither.Failures, []string{"supplied: qits-system runner image pins: IllegalStateException: " +
		"no 'runnerImages' document was supplied, so this source is unanswered"})
	for name, doc := range map[string]string{
		"no object":            `[]`,
		"no pins":              `{"digests":["` + nodeContent + `"]}`,
		"no digests":           `{"pins":[{"image":"qits/workspace","version":"1"}]}`,
		"no image at all":      `{"pins":[],"digests":[]}`,
		"a pin without a tag":  `{"pins":[{"image":"qits/workspace"}],"digests":[]}`,
		"a digest as a tag":    `{"pins":[{"image":"qits/workspace","version":"` + nodeContent + `"}],"digests":[]}`,
		"a registry host":      `{"pins":[{"image":"registry.qits.example.org/qits/workspace","version":"1"}],"digests":[]}`,
		"a short digest":       `{"pins":[{"image":"qits/workspace","version":"1"}],"digests":["sha256:abc"]}`,
		"a digest as an entry": `{"pins":[],"digests":[{"image":"qits/workspace","digest":"` + nodeContent + `"}]}`,
	} {
		for _, runnerImages := range []string{"", runnerImagesDoc} {
			p := readNodeImages(t, runnerImages, doc)
			if p.Complete() || len(p.Failures) != 1 || !strings.HasPrefix(p.Failures[0], "supplied: nodes-control node images: ") {
				t.Errorf("%s: %q", name, p.Failures)
			}
			equal(t, name+": nothing half-folded", len(p.NodeImages)+len(p.NodeDigests), 0)
		}
	}
	broken := readNodeImages(t, `{"targets":[]}`, nodeImagesDoc)
	equal(t, "unreadable runner images beside good node images", broken.Complete(), false)
}
