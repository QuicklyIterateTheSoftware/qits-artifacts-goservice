// Package docsgc is the garbage collection adapter of the docs repositories
// (DocsGcAdapter; java-surface.md, section 17.2.5).
//
// One published version of a site is one identity, "<site>@<version>". A
// file is never an identity: a version is deleted whole, with every file,
// or not at all. A calver version is a release; any other version (a commit
// sha) is a working artifact. Nothing outside this service pins a docs
// version, so the type has no keep rule of its own: the engine keeps the
// newest two releases of each site, and a digest pin keeps what holds the
// pinned bytes.
//
// Changelog sites ("@changelog/...") are never listed, so they are never
// deleted.
package docsgc

import (
	"context"
	"regexp"
	"strings"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/docs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/pins"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/settings"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
)

// Strategy is the Java class name. It is on the wire.
const Strategy = "DocsGcStrategy"

// Note is the strategy's note in the reports. The Java strategy has none.
const Note = ""

// ChangelogScope starts the name of every changelog site.
const ChangelogScope = "@changelog/"

// goneSincePlanning and goneAtDelete are Java's two sentences for a version
// that is no longer there. They are on the wire.
const (
	goneSincePlanning = "no such docs row — the store moved since planning"
	goneAtDelete      = " to collect — the store moved since the plan was computed"
)

var calver = regexp.MustCompile(`^\d{4}\.\d{1,4}\.\d+$`)

// Adapter implements engine.Adapter for the DOCS type. Make one per run.
type Adapter struct {
	d *app.Deps
	s settings.Settings
}

// New returns the adapter of one run.
func New(d *app.Deps, s settings.Settings) *Adapter { return &Adapter{d: d, s: s} }

// Type is repositories.Docs.
func (a *Adapter) Type() repositories.Type { return repositories.Docs }

// Enumerate lists one candidate per published version of every site in
// every docs repository, except the changelog sites.
func (a *Adapter) Enumerate(ctx context.Context) ([]engine.Candidate, error) {
	rows, err := a.d.Queries().ListRepositories(ctx)
	if err != nil {
		return nil, err
	}
	out := []engine.Candidate{}
	for _, repository := range rows {
		if repository.Type != repositories.Docs.Key {
			continue
		}
		versions, err := docs.Versions(ctx, a.d.DB, repository.Name)
		if err != nil {
			return nil, err
		}
		for _, v := range versions {
			if strings.HasPrefix(v.Name, ChangelogScope) {
				continue
			}
			blobs, err := blobsOf(ctx, a.d, v)
			if err != nil {
				return nil, err
			}
			out = append(out, candidateOf(v, blobs))
		}
	}
	return out, nil
}

func candidateOf(v docs.Version, blobs []engine.Blob) engine.Candidate {
	last := v.PublishedAt
	if v.AccessedAt != nil && v.AccessedAt.After(last) {
		last = *v.AccessedAt
	}
	c := Shell(v.Repository, v.Name, v.Version)
	c.LastAccessAt, c.Blobs, c.StampedAt = last, blobs, stampOf(v)
	return c
}

// Shell is the identity of a version as Enumerate names it, with no blobs
// and no times: also for a version the old Java store holds (the
// migration, engine.Foreign).
func Shell(repository, name, version string) engine.Candidate {
	return engine.Candidate{
		Repository: repository,
		Identity:   name + "@" + version,
		// The newest-2 rule counts per site: two sites must not use each
		// other's places.
		Group:    repository + "/" + name,
		Released: calver.MatchString(version),
	}
}

// stampOf is the version's own stamp for the grace window. Java uses the
// publish time. Here a version copied from the Java service keeps that
// service's (old) publish time, so the later of it and the arrival in this
// store is used: a copy that just arrived is young, also before any of its
// files has been read.
func stampOf(v docs.Version) time.Time {
	if v.StoredAt.After(v.PublishedAt) {
		return v.StoredAt
	}
	return v.PublishedAt
}

func blobsOf(ctx context.Context, d *app.Deps, v docs.Version) ([]engine.Blob, error) {
	stored, err := docs.VolumeFiles(ctx, d.DB, v.Repository, v.Name, v.Version)
	if err != nil {
		return nil, err
	}
	blobs := make([]engine.Blob, 0, len(stored))
	for _, f := range stored {
		blobs = append(blobs, engine.FileBlob(f.Path, f.SHA256, f.Size, f.StoredAt))
	}
	return blobs, nil
}

// PinnedBy keeps nothing: no pin source names a docs version.
func (a *Adapter) PinnedBy(context.Context, []engine.Candidate, *pins.Pins) (engine.Pinned, error) {
	return engine.None, nil
}

// Less orders two versions, oldest first. Every calver version is newer than
// any other version. Two calver versions compare by their numbers (so
// 2026.9.10 is older than 2026.101.10, which text order gets wrong). Two
// other versions compare by last read, never by their text: a sha has no
// order. Ties compare by identity.
func (a *Adapter) Less(left, right engine.Candidate) bool {
	lv, rv := versionOf(left.Identity), versionOf(right.Identity)
	lc, rc := calver.MatchString(lv), calver.MatchString(rv)
	if lc != rc {
		return rc
	}
	c := 0
	if lc {
		c = compareCalver(lv, rv)
	} else {
		c = left.LastAccessAt.Compare(right.LastAccessAt)
	}
	if c != 0 {
		return c < 0
	}
	return left.Identity < right.Identity
}

// compareCalver compares two calver versions part by part, as numbers. It
// compares the digits, so a part of any length cannot overflow.
func compareCalver(a, b string) int {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := range as {
		x, y := strings.TrimLeft(as[i], "0"), strings.TrimLeft(bs[i], "0")
		if len(x) != len(y) {
			if len(x) < len(y) {
				return -1
			}
			return 1
		}
		if c := strings.Compare(x, y); c != 0 {
			return c
		}
	}
	return 0
}

// split cuts an identity at the last "@": a site name may start with one, a
// version never holds one.
func split(identity string) (name, version string, ok bool) {
	at := strings.LastIndex(identity, "@")
	if at < 0 {
		return "", "", false
	}
	return identity[:at], identity[at+1:], true
}

func versionOf(identity string) string {
	_, version, _ := split(identity)
	return version
}

// Delete removes the dead versions of the plan, each with all its files,
// through docs.Delete.
func (a *Adapter) Delete(ctx context.Context, plan engine.Plan, grace engine.Grace) (engine.Applied, error) {
	applied := engine.Applied{Deleted: []engine.Identity{}, Withheld: []engine.Identity{}, Errors: []string{}, Freed: []engine.Blob{}}
	for _, dead := range plan.Dead {
		if err := ctx.Err(); err != nil {
			return applied, err
		}
		name, version, ok := split(dead.Identity.Identity)
		if !ok {
			applied.Errors = append(applied.Errors, dead.Identity.Identity+": not a docs identity (<site>@<version>)")
			continue
		}
		a.deleteOne(ctx, dead, name, version, grace, &applied)
	}
	return applied, nil
}

func (a *Adapter) deleteOne(ctx context.Context, dead engine.Dead, name, version string, grace engine.Grace, applied *engine.Applied) {
	identity := dead.Identity.Identity
	fail := func(err error) { applied.Errors = append(applied.Errors, identity+": "+err.Error()) }
	// Read the version again: the store may have moved since the plan.
	versions, err := docs.SiteVersions(ctx, a.d.DB, dead.Repository, name)
	if err != nil {
		fail(err)
		return
	}
	var row *docs.Version
	for i := range versions {
		if versions[i].Version == version {
			row = &versions[i]
		}
	}
	if row == nil {
		applied.Errors = append(applied.Errors, identity+": "+goneSincePlanning)
		applied.AlreadyGone++
		return
	}
	blobs, err := blobsOf(ctx, a.d, *row)
	if err != nil {
		fail(err)
		return
	}
	// A young version or one young file withholds the whole version: the
	// version is what would be deleted.
	if grace.Holds(stampOf(*row), blobs) {
		applied.Withheld = append(applied.Withheld, dead.Identity)
		return
	}
	there, err := docs.Delete(ctx, a.d, dead.Repository, name, version)
	if err != nil {
		fail(err)
		return
	}
	if !there {
		applied.Errors = append(applied.Errors, identity+": no such docs site "+name+"@"+version+goneAtDelete)
		applied.AlreadyGone++
		return
	}
	applied.Deleted = append(applied.Deleted, dead.Identity)
	applied.Freed = append(applied.Freed, blobs...)
}
