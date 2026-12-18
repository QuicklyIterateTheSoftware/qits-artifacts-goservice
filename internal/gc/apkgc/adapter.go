// Package apkgc is the garbage collection of the Android packages: the
// adapter of the type "apk-packages" (qits-4176).
//
// One identity is one published version, "<name>@<version>". Every version
// is a release: publishes come from the release pipeline and a version never
// changes.
//
// Kept, in this order: a version a coordinate on some repository's main
// names (the maintenance pins of ecosystem "apk"); then the engine's rule
// (the newest two versions of every name, by publish time, the order the
// public "latest" reads).
//
// There is no tombstone: a deleted version may be published again.
package apkgc

import (
	"context"
	"errors"
	"strings"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/apk"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/pins"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/settings"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
)

// Strategy is the name the reports print. The Java service had no such type.
const Strategy = "ApkPackagesGcStrategy"

// Note is empty.
const Note = ""

// at separates a package's name from its version. A name has no "@", so the
// first one is the separator.
const at = "@"

// Adapter is the facts of the type "apk-packages". Make one per run.
type Adapter struct {
	d *app.Deps
	s settings.Settings
}

// New makes the adapter of one run.
func New(d *app.Deps, s settings.Settings) *Adapter { return &Adapter{d: d, s: s} }

var _ engine.Adapter = (*Adapter)(nil)

// Type is the repository type.
func (a *Adapter) Type() repositories.Type { return repositories.APKPackages }

func blobOf(e apk.Entry) engine.Blob {
	return engine.FileBlob(e.Path, e.SHA256, e.SizeBytes, e.StoredAt)
}

// Enumerate lists every version of every repository of the type.
func (a *Adapter) Enumerate(ctx context.Context) ([]engine.Candidate, error) {
	rows, err := a.d.Queries().ListRepositories(ctx)
	if err != nil {
		return nil, err
	}
	candidates := []engine.Candidate{}
	for _, row := range rows {
		if row.Type != repositories.APKPackages.Key {
			continue
		}
		entries, err := apk.List(ctx, a.d.DB, row.Name)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			// The publish counts as the first read, so a version nobody has
			// fetched yet reads as young, not as never read.
			lastAccess := e.PublishedAt
			if e.AccessedAt != nil && e.AccessedAt.After(lastAccess) {
				lastAccess = *e.AccessedAt
			}
			c := Shell(e.Repository, e.Name, e.Version)
			c.LastAccessAt, c.Blobs, c.StampedAt = lastAccess, []engine.Blob{blobOf(e)}, e.PublishedAt
			candidates = append(candidates, c)
		}
	}
	return candidates, nil
}

// Shell is the identity of a version as Enumerate names it, with no blobs
// and no times.
func Shell(repository, name, version string) engine.Candidate {
	return engine.Candidate{
		Repository: repository,
		Identity:   name + at + version,
		// The group is the package, so two packages never spend each
		// other's "newest two" slots.
		Group:    repository + "/" + name,
		Released: true,
	}
}

// PinnedBy returns the keeps of this type: a version the maintenance pins
// name under "apk", spelled "<name>@<version>" as the identity.
func (a *Adapter) PinnedBy(_ context.Context, _ []engine.Candidate, p *pins.Pins) (engine.Pinned, error) {
	return func(c engine.Candidate) string {
		return p.PinsApkCoordinate(c.Identity)
	}, nil
}

// Less orders two candidates oldest first: by publish time, the order of
// the public "latest", ties by identity.
func (a *Adapter) Less(x, y engine.Candidate) bool {
	if !x.StampedAt.Equal(y.StampedAt) {
		return x.StampedAt.Before(y.StampedAt)
	}
	return x.Identity < y.Identity
}

// errYoung is the answer of the last check under the file's lock.
var errYoung = errors.New("the apk is inside the grace window")

// Delete removes the dead versions: the row and the file of each together,
// in its own transaction (apk.DeleteIf).
func (a *Adapter) Delete(ctx context.Context, plan engine.Plan, grace engine.Grace) (engine.Applied, error) {
	applied := engine.Applied{Deleted: []engine.Identity{}, Withheld: []engine.Identity{}, Errors: []string{}, Freed: []engine.Blob{}}
	for _, dead := range plan.Dead {
		if err := ctx.Err(); err != nil {
			return applied, err
		}
		identity := dead.Identity.Identity
		fail := func(err error) { applied.Errors = append(applied.Errors, identity+": "+err.Error()) }
		name, version, ok := strings.Cut(identity, at)
		if !ok {
			fail(errors.New("not a <name>@<version> identity"))
			continue
		}
		if _, found, err := apk.Find(ctx, a.d.DB, dead.Repository, name, version); err != nil {
			fail(err)
			continue
		} else if !found {
			applied.Errors = append(applied.Errors, identity+": "+gone(name, version))
			applied.AlreadyGone++
			continue
		}
		// The grace check runs under the lock of the file's row, on the
		// stamps as they are now.
		var freed engine.Blob
		deleted, err := apk.DeleteIf(ctx, a.d, dead.Repository, name, version, func(e apk.Entry) error {
			freed = blobOf(e)
			if grace.Holds(e.PublishedAt, []engine.Blob{freed}) {
				return errYoung
			}
			return nil
		})
		switch {
		case errors.Is(err, errYoung):
			applied.Withheld = append(applied.Withheld, dead.Identity)
		case err != nil:
			fail(err)
		case !deleted:
			applied.Errors = append(applied.Errors, identity+": "+gone(name, version))
			applied.AlreadyGone++
		default:
			applied.Deleted = append(applied.Deleted, dead.Identity)
			applied.Freed = append(applied.Freed, freed)
		}
	}
	return applied, nil
}

// gone is the sentence for a version that went between the plan and the delete.
func gone(name, version string) string {
	return "no such apk " + name + at + version + " to collect — the store moved since the plan was computed"
}
