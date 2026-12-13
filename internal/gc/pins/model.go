// Package pins is what the platform still needs from this store: the pins of
// one GC run (java-surface.md, Part 16 sections 3 and 4).
//
// A run reads the four sources once: from the documents in the request
// (supplied mode) or over HTTP (fetch mode), never both. One source that
// does not answer makes the pins incomplete, and an incomplete run deletes
// nothing.
package pins

import (
	"regexp"
	"strings"
	"time"
)

// The rule sentences. They are on the wire, with the history names of the
// services in them: do not change a letter.
const (
	ByCD              = "pinned by a qits-platform-deployments deployment"
	ByCI              = "pinned by qits-ci daemon ladder"
	ByManifest        = "referenced by a repository manifest on main (qits-platform-maintenance dependency pins)"
	ByCarriedDaemon   = "a daemon binary carried by a coordinate a repository manifest on main references (qits-platform-maintenance dependency pins)"
	ByWorkspaceLaunch = "the image qits-workspaces would launch today (effective pin)"
	ByProjectLaunch   = "the image qits-projects would launch today (effective pin)"
)

// Digest is a blob id: 64 lower-case hex characters.
var Digest = regexp.MustCompile(`^[0-9a-f]{64}$`)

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
	// DaemonName and DaemonVersions: the CI daemon ladder. Only a supplied
	// ciDaemon fills them, and Blobs, since qits-ci retired (qits-3878).
	DaemonName     string
	DaemonVersions Set
	// Blobs: sha256 ids (64 hex) a pin names directly.
	Blobs Set
	// The maintenance pins, by ecosystem. Maven: "g:a:v". npm: "name@version".
	// Docker: "repository/image:tag". Go: "module@version". Daemon: "name@version".
	MavenDependencies, NpmDependencies, ManifestImages, DaemonDependencies, GoDependencies Set
	// The launch images: "repository/image:tag".
	WorkspaceLaunchImages, ProjectLaunchImages Set
	// Failures: one sentence per source that did not answer.
	Failures []string
	// Sources: the four sources, in the order deployments, maintenance,
	// workspaces, projects; a supplied ciDaemon (retired, qits-3878) after
	// deployments.
	Sources []Source
}

// None is a complete answer that pins nothing.
func None() *Pins {
	return &Pins{
		Deployments: map[string]Set{}, DaemonVersions: Set{}, Blobs: Set{},
		MavenDependencies: Set{}, NpmDependencies: Set{}, ManifestImages: Set{}, DaemonDependencies: Set{}, GoDependencies: Set{},
		WorkspaceLaunchImages: Set{}, ProjectLaunchImages: Set{},
		Failures: []string{}, Sources: []Source{},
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

// PinsDaemonVersion: the CI ladder names this daemon version.
func (p *Pins) PinsDaemonVersion(name, version string) string {
	if p.DaemonName == name && p.DaemonVersions.Has(version) {
		return ByCI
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

// PinsAnyBlob: one of the ids is pinned by digest.
func (p *Pins) PinsAnyBlob(ids []string) string {
	for _, id := range ids {
		if p.Blobs.Has(id) {
			return ByCI
		}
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
