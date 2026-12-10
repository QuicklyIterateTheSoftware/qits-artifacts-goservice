// Package engine is the one retention rule of the garbage collection and the
// seam every repository type plugs into (java-surface.md, Part 16 section 6
// and Part 17 section 17.1).
//
// A type's adapter names its identities (a tag, a version, a coordinate) and
// says which of them something still needs. The engine decides: an identity
// is kept when a pin or the adapter names it, or when it is one of the newest
// two releases of its group; the rest is dead once unread for longer than the
// type's window.
//
// What differs from the Java service: there a blob was shared between rows
// of every type and a separate sweep removed blobs that lost their last row.
// Here a file belongs to exactly one identity, so an adapter deletes an
// identity's rows and files together, through the family's own Go API. Only
// OCI blobs are shared (between manifests); the OCI store sweeps them itself.
package engine

import (
	"context"
	"sort"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/pins"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/settings"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
)

// ReleasesKept is how many of the newest releases of a group are always kept.
// It is a constant in the Java service too, not a setting.
const ReleasesKept = 2

// SweepLock is the name of the advisory lock (app.Lock) that a sweep and a
// purge hold: one of them runs at a time, in either process.
const SweepLock = "gc:sweep"

// The engine's rule sentences. They are on the wire.
const KeptRelease = "among the last 2 released versions of this identity group — releases are kept by policy, not by access"

// KeptAccessed is the rule of an identity read inside the window.
func KeptAccessed(window time.Duration) string {
	return "accessed inside the " + settings.ISO(window) + " window"
}

// DeadUnaccessed is the rule of a dead identity.
func DeadUnaccessed(window time.Duration) string {
	return "superseded and unaccessed for longer than " + settings.ISO(window)
}

// Rule is the sentence of the own engine in the configuration echo.
func Rule(window time.Duration) string {
	rule := "own: always keep the last 2 released versions of every identity group and everything a live pin names; delete the rest once unaccessed for longer than " + settings.ISO(window) + ". "
	if window == 0 {
		return rule + "The window is zero, so the keep-classes ARE the retention policy: an identity nothing names is condemned on the run that finds it, and use keeps nothing alive on its own."
	}
	return rule + "An older release still being installed is accessed, so use keeps it alive where policy no longer does."
}

// Blob is one thing on the volume that an identity holds: a file of a plain
// family, or a blob of the OCI store.
type Blob struct {
	// Key is unique on the volume: "file:<volume path>" or "oci:<sha256 hex>".
	Key string
	// ID is the sha256 of the bytes, 64 hex characters. The reports print it
	// and a digest pin matches it. Two files with the same bytes share it.
	ID string
	// Size is the size on the volume, in bytes.
	Size int64
	// StoredAt is when the bytes arrived; zero when not known.
	StoredAt time.Time
}

// FileBlob is the blob of one stored file (a stored_file row).
func FileBlob(path, sha256 string, size int64, storedAt time.Time) Blob {
	return Blob{Key: "file:" + path, ID: sha256, Size: size, StoredAt: storedAt}
}

// OCIBlob is one blob of the OCI store. hex is the digest without "sha256:".
func OCIBlob(hex string, size int64, storedAt time.Time) Blob {
	return Blob{Key: "oci:" + hex, ID: hex, Size: size, StoredAt: storedAt}
}

// Candidate is one identity that exists now (GcCandidate).
type Candidate struct {
	// Repository is the repository row's name.
	Repository string
	// Identity is the type's own coordinate: "image:tag", "name@version", "g:a:v".
	Identity string
	// Group is what the "newest 2 releases" rule counts within. It starts
	// with the repository name.
	Group string
	// Released: this identity is a release, in the type's own meaning.
	Released bool
	// LastAccessAt is the later of the publish time and the last read. Never zero.
	LastAccessAt time.Time
	// Blobs is everything the identity names on the volume.
	Blobs []Blob
	// StampedAt is the identity's own row stamp, set at publish and moved by
	// no read. Zero when the type has none.
	StampedAt time.Time
}

// BlobIDs are the sha256 ids of the candidate's blobs.
func (c Candidate) BlobIDs() []string {
	ids := make([]string, 0, len(c.Blobs))
	for _, b := range c.Blobs {
		ids = append(ids, b.ID)
	}
	return ids
}

// Key names one identity in one repository.
type Key struct{ Repository, Identity string }

// Key is the candidate's key.
func (c Candidate) Key() Key { return Key{c.Repository, c.Identity} }

// Identity is one identity in a report, with the rule that decided it
// (GcIdentity). The field order is the wire order.
type Identity struct {
	Repository string `json:"repository"`
	Identity   string `json:"identity"`
	Rule       string `json:"rule"`
}

// Pinned answers the rule sentence that keeps a candidate, or "".
type Pinned func(c Candidate) string

// None keeps nothing.
func None(Candidate) string { return "" }

// Keeps joins a type's own keeps with the digest floor: a pin that names a
// sha256 keeps every identity that holds those bytes (OwnGcStrategy.keeps).
func Keeps(byCoordinate Pinned, p *pins.Pins) Pinned {
	return func(c Candidate) string {
		if rule := byCoordinate(c); rule != "" {
			return rule
		}
		return p.PinsAnyBlob(c.BlobIDs())
	}
}

// Dead is one identity a plan condemns, with what a sweep needs to judge it
// again: its blobs and its own stamp.
type Dead struct {
	Identity
	Blobs     []Blob
	StampedAt time.Time
}

// Plan is what one type would delete now (GcStrategy.Plan).
type Plan struct {
	// Dead and Kept are sorted by repository, then identity.
	Dead []Dead
	Kept []Identity
	// Retained are the keys of the blobs that stay whatever dies: those of
	// the kept identities, and those the type holds outside its candidates.
	Retained map[string]struct{}
	// Warnings are the broken identities the type found (Warner, Prober).
	Warnings []Warning
}

// Warning is one broken identity the GC found: a document it could not
// read, and what it did about it.
type Warning struct {
	Type       string `json:"type"`
	Repository string `json:"repository"`
	Identity   string `json:"identity"`
	// Problem is what was wrong.
	Problem string `json:"problem"`
	// Action is what the GC did: what it kept, or what it removed.
	Action string `json:"action"`
}

// Warner is an adapter that warns about broken identities. Its PinnedBy
// notes each; Warnings answers them for the last PinnedBy.
type Warner interface {
	Warnings() []Warning
}

// Grace is the grace window of one run: nothing stamped after StartsAt is
// deleted. It closes the gap between a publish and the pin that names it; it
// is not retention.
type Grace struct {
	StartsAt time.Time
	Period   time.Duration
}

// GraceAt is the window of a run that starts at now.
func GraceAt(now time.Time, period time.Duration) Grace {
	return Grace{StartsAt: now.Add(-period), Period: period}
}

// Young: the stamp is known and inside the window.
func (g Grace) Young(t time.Time) bool { return !t.IsZero() && t.After(g.StartsAt) }

// Holds reports whether an identity is withheld whole: its own stamp or any
// of its blobs is inside the window.
func (g Grace) Holds(stampedAt time.Time, blobs []Blob) bool {
	if g.Young(stampedAt) {
		return true
	}
	for _, b := range blobs {
		if g.Young(b.StoredAt) {
			return true
		}
	}
	return false
}

// Applied is what a type's delete did.
type Applied struct {
	// Deleted are gone: rows and files. Withheld were left whole for the
	// next run, because of the grace window.
	Deleted, Withheld []Identity
	// Errors has one line per identity that could not be deleted.
	Errors []string
	// Freed are the blobs removed from the volume.
	Freed []Blob
	// AlreadyGone counts dead identities that were gone at delete time.
	// StillReferenced counts things the store kept because something still
	// names them.
	AlreadyGone, StillReferenced int
	// Warnings are the broken items the delete worked around.
	Warnings []Warning
}

// Adapter is one repository type's facts (GcTypeAdapter).
type Adapter interface {
	// Type is the repository type.
	Type() repositories.Type
	// Enumerate lists every identity that exists now. It changes nothing.
	Enumerate(ctx context.Context) ([]Candidate, error)
	// PinnedBy returns the type's keep classes. It gets the whole list,
	// because many keeps are facts about a group. An adapter that cannot
	// finish a keep closure keeps everything (it never returns a partial
	// answer as if it were whole).
	PinnedBy(ctx context.Context, candidates []Candidate, p *pins.Pins) (Pinned, error)
	// Less orders two candidates, oldest first. Only the newest releases of
	// a group are picked with it.
	Less(a, b Candidate) bool
	// Delete removes the dead identities of a plan, rows and files together,
	// through the family's Go API. It reads each identity again first: a gone
	// one is an error line, a young one is withheld whole. One failing
	// identity never stops the others.
	Delete(ctx context.Context, plan Plan, grace Grace) (Applied, error)
}

// Holder is an adapter whose type keeps blobs alive outside its candidates
// (OCI: a tagged manifest is no candidate, but it holds its layers).
type Holder interface {
	// Held returns the keys of those blobs.
	Held(ctx context.Context) (map[string]struct{}, error)
}

// LastReleases returns the newest ReleasesKept releases of every group, as
// indexes into candidates (OwnArtifactsStrategy.lastReleasesPerGroup).
func LastReleases(candidates []Candidate, less func(a, b Candidate) bool) map[int]struct{} {
	byGroup := map[string][]int{}
	var groups []string
	for i, c := range candidates {
		if !c.Released {
			continue
		}
		if _, seen := byGroup[c.Group]; !seen {
			groups = append(groups, c.Group)
		}
		byGroup[c.Group] = append(byGroup[c.Group], i)
	}
	keep := map[int]struct{}{}
	for _, group := range groups {
		releases := byGroup[group]
		sort.SliceStable(releases, func(i, j int) bool { return less(candidates[releases[i]], candidates[releases[j]]) })
		from := len(releases) - ReleasesKept
		if from < 0 {
			from = 0
		}
		for _, i := range releases[from:] {
			keep[i] = struct{}{}
		}
	}
	return keep
}

// OwnPlan is the one rule (OwnArtifactsStrategy.plan). For each candidate the
// first match wins: a keep sentence, the newest releases of its group, dead
// when last read before now-window, else kept as read inside the window.
// held are blob keys the type keeps outside its candidates; nil when none.
func OwnPlan(less func(a, b Candidate) bool, candidates []Candidate, window time.Duration, now time.Time, keeps Pinned, held map[string]struct{}) Plan {
	cut := now.Add(-window)
	belt := LastReleases(candidates, less)
	plan := Plan{Dead: []Dead{}, Kept: []Identity{}, Retained: map[string]struct{}{}}
	for key := range held {
		plan.Retained[key] = struct{}{}
	}
	keep := func(c Candidate, rule string) {
		plan.Kept = append(plan.Kept, Identity{c.Repository, c.Identity, rule})
		for _, b := range c.Blobs {
			plan.Retained[b.Key] = struct{}{}
		}
	}
	for i, c := range candidates {
		if rule := keeps(c); rule != "" {
			keep(c, rule)
		} else if _, in := belt[i]; in {
			keep(c, KeptRelease)
		} else if c.LastAccessAt.Before(cut) {
			plan.Dead = append(plan.Dead, Dead{
				Identity: Identity{c.Repository, c.Identity, DeadUnaccessed(window)},
				Blobs:    c.Blobs, StampedAt: c.StampedAt,
			})
		} else {
			keep(c, KeptAccessed(window))
		}
	}
	sort.SliceStable(plan.Dead, func(i, j int) bool { return lessIdentity(plan.Dead[i].Identity, plan.Dead[j].Identity) })
	sort.SliceStable(plan.Kept, func(i, j int) bool { return lessIdentity(plan.Kept[i], plan.Kept[j]) })
	return plan
}

// SortIdentities sorts identities as a plan does: by repository, then identity.
func SortIdentities(ids []Identity) {
	sort.SliceStable(ids, func(i, j int) bool { return lessIdentity(ids[i], ids[j]) })
}

func lessIdentity(a, b Identity) bool {
	if a.Repository != b.Repository {
		return a.Repository < b.Repository
	}
	return a.Identity < b.Identity
}

// NothingDies is the plan of a type that never deletes.
func NothingDies() Plan {
	return Plan{Dead: []Dead{}, Kept: []Identity{}, Retained: map[string]struct{}{}}
}

// Figures are the blob counts of a plan.
type Figures struct {
	// Released is how many blobs the dead identities name.
	Released int
	// Sweepable are the blobs a sweep would remove: named by a dead identity
	// and retained by nothing. Withheld are those of them a run now would
	// leave because of the grace window (empty when no grace was given).
	// Both are sorted by id, then key.
	Sweepable, Withheld []Blob
}

// Bytes sums the sizes.
func Bytes(blobs []Blob) (n int64) {
	for _, b := range blobs {
		n += b.Size
	}
	return n
}

// Figures computes what a plan frees. With a repository it counts only that
// repository's dead identities, and a blob another repository's dead also
// name stays (the per-repository figures are not additive, as in Java's
// Plan.scopedTo). With a grace window, a blob is withheld when its identity
// is withheld whole or the blob itself is young.
func (p Plan) Figures(repository string, grace *Grace) Figures {
	retained := p.Retained
	if repository != "" {
		retained = map[string]struct{}{}
		for key := range p.Retained {
			retained[key] = struct{}{}
		}
		for _, d := range p.Dead {
			if d.Repository != repository {
				for _, b := range d.Blobs {
					retained[b.Key] = struct{}{}
				}
			}
		}
	}
	released := map[string]Blob{}
	held := map[string]struct{}{}
	for _, d := range p.Dead {
		if repository != "" && d.Repository != repository {
			continue
		}
		whole := grace != nil && grace.Holds(d.StampedAt, d.Blobs)
		for _, b := range d.Blobs {
			released[b.Key] = b
			if whole {
				held[b.Key] = struct{}{}
			}
		}
	}
	out := Figures{Released: len(released), Sweepable: []Blob{}, Withheld: []Blob{}}
	for key, b := range released {
		if _, kept := retained[key]; kept {
			continue
		}
		if _, whole := held[key]; whole || (grace != nil && grace.Young(b.StoredAt)) {
			out.Withheld = append(out.Withheld, b)
			continue
		}
		out.Sweepable = append(out.Sweepable, b)
	}
	byID := func(blobs []Blob) {
		sort.Slice(blobs, func(i, j int) bool {
			if blobs[i].ID != blobs[j].ID {
				return blobs[i].ID < blobs[j].ID
			}
			return blobs[i].Key < blobs[j].Key
		})
	}
	byID(out.Sweepable)
	byID(out.Withheld)
	return out
}

// KeptWholeType is the action of a warning for a broken identity that the
// keep closure reaches or keeps: its closure is unknown and may name any
// identity of the type, so the type deletes nothing that run.
func KeptWholeType(wire string) string {
	return "kept every " + wire + " identity this run: the closure of a kept identity is unknown, and it may name anything"
}

// CollectedBroken is the action of a warning for a broken identity that no
// rule keeps: it is dead, and goes like any other.
const CollectedBroken = "no rule keeps it, so it is collected as dead"

// Prober is an adapter that can tell whether a dead identity is broken. The
// identity goes all the same; the probe only names it in a warning.
type Prober interface {
	Probe(ctx context.Context, dead []Dead) []Warning
}
