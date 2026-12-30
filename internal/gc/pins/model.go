// Package pins is what the platform still needs from this store: the pins of
// one GC run (java-surface.md, Part 16 sections 3 and 4).
//
// A run reads its sources once: from the documents in the request (supplied
// mode) or over HTTP (fetch mode), never both. In fetch mode nobody names the
// images in use on the nodes, so that pin set is never complete (qits-6007). One source that
// does not answer makes the pins incomplete, and an incomplete run deletes
// nothing.
package pins

import (
	"strings"
	"time"
)

// The rule sentences. They are on the wire, with the history names of the
// services in them: do not change a letter.
const (
	ByCD              = "pinned by a qits-platform-deployments deployment"
	ByManifest        = "referenced by a repository manifest on main (qits-platform-maintenance dependency pins)"
	ByCarriedDaemon   = "a daemon binary carried by a coordinate a repository manifest on main references (qits-platform-maintenance dependency pins)"
	ByWorkspaceLaunch = "the image qits-workspaces would launch today (effective pin)"
	ByProjectLaunch   = "the image qits-projects would launch today (effective pin)"
	// ByRunnerImage: qits-system's runner image pins (qits-4786), every
	// target's effective pin and the version it last ran, connected or not.
	ByRunnerImage = "the runner image a target is pinned to or runs (qits-system runner image pins)"
	// ByDigestInUse: an image a container on a target uses, by digest, so whether
	// or not a tag names it (qits-5448); also a manifest its index names.
	ByDigestInUse = "used by digest by a container on a target, or part of such an image (qits-system images in use)"
	// ByNodeImage: nodes-control names the image, by its tag or its content (qits-5958).
	ByNodeImage = "an image that a node has or is to run (nodes-control images of the nodes)"
	// ByBaselineRef: the git host found the blob in a .ref file (qits-5380).
	ByBaselineRef = "named by a .baselines/**/*.ref file of a kept release or a branch (qits-githost baseline pins)"
)

// Set is a set of texts.
type Set map[string]struct{}

// Has reports whether the set holds s.
func (s Set) Has(v string) bool { _, ok := s[v]; return ok }

// Add puts s into the set.
func (s Set) Add(v string) { s[v] = struct{}{} }

// Source is one pin source in a report (GcPinSource). The field order is the
// wire order.
type Source struct {
	// Source is the service's history name; "supplied: " before it when the
	// document came in the request.
	Source string `json:"source"`
	// URL is the address read; empty when supplied.
	URL string `json:"url"`
	// Answered: false makes the run refuse.
	Answered bool `json:"answered"`
	// Outcome is one sentence, or the failure.
	Outcome    string    `json:"outcome"`
	ReadAt     time.Time `json:"readAt"`
	TookMillis int64     `json:"tookMillis"`
	PinCount   int       `json:"pinCount"`
	// Keeps are the keep identities, sorted. Never nil.
	Keeps []string `json:"keeps"`
}

// Pins is every pin of one run (GcPins). Every match is exact text: no
// prefix, no range, no case folding.
type Pins struct {
	// Deployments: application name -> the image tags its deployments pin.
	Deployments map[string]Set
	// The maintenance pins, by ecosystem. Maven: "g:a:v". npm: "name@version".
	// Docker: "repository/image:tag". Go: "module@version". Daemon: "name@version".
	// Apk: "name@version" (qits-4176).
	MavenDependencies, NpmDependencies, ManifestImages, DaemonDependencies, GoDependencies, ApkDependencies Set
	// The launch images: "repository/image:tag".
	WorkspaceLaunchImages, ProjectLaunchImages Set
	// RunnerImages: the runner images a target is pinned to or runs,
	// "repository/image:tag" (qits-4786).
	RunnerImages Set
	// DigestsInUse: the images containers on the targets use, by digest,
	// "repository/image@sha256:<hex>" (qits-5448).
	DigestsInUse Set
	// NodeImages: the images the nodes have or are to run, "repository/image:tag",
	// and NodeDigests: the same by content, "sha256:<hex>" (qits-5958).
	NodeImages, NodeDigests Set
	// Baselines are the test baselines the git host names (qits-5380); nil
	// when the caller sent none.
	Baselines *Baselines
	// Failures: one sentence per source that did not answer.
	Failures []string
	// Sources: in the order deployments, maintenance, workspaces, projects,
	// system (only when the document came in the request); then nodes-control, when its images were
	// sent or no pins were (system is left out when only they were), and the git host, when
	// baselines were sent.
	Sources []Source
}

// None is a complete answer that pins nothing.
func None() *Pins {
	return &Pins{
		Deployments:       map[string]Set{},
		MavenDependencies: Set{}, NpmDependencies: Set{}, ManifestImages: Set{}, DaemonDependencies: Set{}, GoDependencies: Set{},
		ApkDependencies: Set{}, WorkspaceLaunchImages: Set{}, ProjectLaunchImages: Set{},
		RunnerImages: Set{}, DigestsInUse: Set{}, NodeImages: Set{}, NodeDigests: Set{}, Failures: []string{}, Sources: []Source{},
	}
}

// Complete: every source answered.
func (p *Pins) Complete() bool { return len(p.Failures) == 0 }

// WhyIncomplete joins the failures.
func (p *Pins) WhyIncomplete() string { return strings.Join(p.Failures, "; ") }

// Each method below returns the rule sentence of a match, or "".

// PinsImageTag: a deployment pins this tag. image is the bare image name,
// without the repository.
func (p *Pins) PinsImageTag(image, tag string) string {
	if p.Deployments[image].Has(tag) {
		return ByCD
	}
	return ""
}

// PinsCarriedDaemon: a manifest on main carries "name@version".
func (p *Pins) PinsCarriedDaemon(coordinate string) string {
	if p.DaemonDependencies.Has(coordinate) {
		return ByCarriedDaemon
	}
	return ""
}

// PinsMavenCoordinate: "g:a:v".
func (p *Pins) PinsMavenCoordinate(coordinate string) string {
	if p.MavenDependencies.Has(coordinate) {
		return ByManifest
	}
	return ""
}

// PinsNpmCoordinate: "name@version".
func (p *Pins) PinsNpmCoordinate(coordinate string) string {
	if p.NpmDependencies.Has(coordinate) {
		return ByManifest
	}
	return ""
}

// PinsGoCoordinate: "module@version".
func (p *Pins) PinsGoCoordinate(coordinate string) string {
	if p.GoDependencies.Has(coordinate) {
		return ByManifest
	}
	return ""
}

// PinsApkCoordinate: "name@version" of an Android package.
func (p *Pins) PinsApkCoordinate(coordinate string) string {
	if p.ApkDependencies.Has(coordinate) {
		return ByManifest
	}
	return ""
}

// PinsManifestImage: image is the full name, "<repository>/<image>".
func (p *Pins) PinsManifestImage(image, tag string) string {
	if p.ManifestImages.Has(image + ":" + tag) {
		return ByManifest
	}
	return ""
}

// PinsWorkspaceLaunchImage: image is the full name.
func (p *Pins) PinsWorkspaceLaunchImage(image, tag string) string {
	if p.WorkspaceLaunchImages.Has(image + ":" + tag) {
		return ByWorkspaceLaunch
	}
	return ""
}

// PinsProjectLaunchImage: image is the full name.
func (p *Pins) PinsProjectLaunchImage(image, tag string) string {
	if p.ProjectLaunchImages.Has(image + ":" + tag) {
		return ByProjectLaunch
	}
	return ""
}

// PinsDigest: a container on a target uses this manifest or index. image is
// the full name, digest "sha256:<hex>".
func (p *Pins) PinsDigest(image, digest string) string {
	if p.DigestsInUse.Has(image + "@" + digest) {
		return ByDigestInUse
	}
	return ""
}

// PinsNodeImage: a node has this image or is to run it, by this name. image
// is the full name.
func (p *Pins) PinsNodeImage(image, tag string) string {
	if p.NodeImages.Has(image + ":" + tag) {
		return ByNodeImage
	}
	return ""
}

// PinsNodeDigest: a node has the content "sha256:<hex>", by whatever name.
func (p *Pins) PinsNodeDigest(digest string) string {
	if p.NodeDigests.Has(digest) {
		return ByNodeImage
	}
	return ""
}

// PinsRunnerImage: a target is pinned to or runs this runner image. image is
// the full name.
func (p *Pins) PinsRunnerImage(image, tag string) string {
	if p.RunnerImages.Has(image + ":" + tag) {
		return ByRunnerImage
	}
	return ""
}
