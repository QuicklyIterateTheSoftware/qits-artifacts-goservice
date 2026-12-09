// Package daemonsgc is the garbage collection of the daemon binaries
// (java-surface.md, 17.2.7): the adapter of the type "daemon-binaries".
//
// One identity is one published binary, "<name>@<version>". Every binary is
// a release: publishes come from the release pipeline and a version never
// changes.
//
// Kept, in this order: both rungs of the CI daemon ladder (the version a run
// would start and the fallback below it); a binary that a coordinate on some
// repository's main carries (the maintenance "daemon" pins); then the
// engine's rules (a pinned digest, the newest two versions of every daemon).
// The ladder is asked first because a report states one reason per identity,
// and "a runner would start this" is the stronger one.
//
// There is no tombstone: a deleted version may be published again.
package daemonsgc

import (
	"context"
	"errors"
	"regexp"
	"strings"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/daemons"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/pins"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/settings"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
)

// Strategy is the Java class name. The reports print it.
const Strategy = "DaemonBinariesGcStrategy"

// Note is empty: the Java strategy has no note.
const Note = ""

// at separates a daemon's name from its version. A name has no "@", so the
// first one is the separator.
const at = "@"

var (
	// adoptedDigest is the version of an adopted legacy binary: the sha256
	// of its bytes.
	adoptedDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)
	// calver is a release version: <year>.<month><day>.<time>.
	calver = regexp.MustCompile(`^[0-9]{4}\.[0-9]{1,4}\.[0-9]+$`)
)

// Adapter is the facts of the type "daemon-binaries". Make one per run.
type Adapter struct {
	d *app.Deps
	s settings.Settings
}

// New makes the adapter of one run.
func New(d *app.Deps, s settings.Settings) *Adapter { return &Adapter{d: d, s: s} }

var _ engine.Adapter = (*Adapter)(nil)

// Type is the repository type.
func (a *Adapter) Type() repositories.Type { return repositories.DaemonBinaries }

func blobOf(e daemons.Entry) engine.Blob {
	return engine.FileBlob(e.Path, e.SHA256, e.SizeBytes, e.StoredAt)
}

// Enumerate lists every binary of every repository of the type.
func (a *Adapter) Enumerate(ctx context.Context) ([]engine.Candidate, error) {
	rows, err := a.d.Queries().ListRepositories(ctx)
	if err != nil {
		return nil, err
	}
	candidates := []engine.Candidate{}
	for _, row := range rows {
		if row.Type != repositories.DaemonBinaries.Key {
			continue
		}
		entries, err := daemons.List(ctx, a.d.DB, row.Name)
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
			c := Shell(e.Repository, e.Name, e.Version, "")
			c.LastAccessAt, c.Blobs, c.StampedAt = lastAccess, []engine.Blob{blobOf(e)}, e.PublishedAt
			candidates = append(candidates, c)
		}
	}
	return candidates, nil
}

// Shell is the identity of a binary as Enumerate names it, with no times:
// also for a binary the old Java store holds (the migration,
// engine.Foreign). sha256 is the hex digest of its bytes when known: a
// digest pin then keeps it; "" gives no blob.
func Shell(repository, name, version, sha256 string) engine.Candidate {
	c := engine.Candidate{
		Repository: repository,
		Identity:   name + at + version,
		// The group is the daemon, so two daemons never spend each other's
		// "newest two" slots.
		Group:    repository + "/" + name,
		Released: true,
	}
	if sha256 != "" {
		c.Blobs = []engine.Blob{{Key: "foreign:" + sha256, ID: sha256}}
	}
	return c
}

// split cuts an identity at the first "@".
func split(identity string) (name, version string, ok bool) {
	return strings.Cut(identity, at)
}

// PinnedBy returns the keeps of this type: the CI ladder, then a carried
// daemon. The identity goes to the second check as it is: the maintenance
// pins spell "<name>@<version>" the same way.
func (a *Adapter) PinnedBy(_ context.Context, _ []engine.Candidate, p *pins.Pins) (engine.Pinned, error) {
	return func(c engine.Candidate) string {
		if name, version, ok := split(c.Identity); ok {
			if rule := p.PinsDaemonVersion(name, version); rule != "" {
				return rule
			}
		}
		return p.PinsCarriedDaemon(c.Identity)
	}, nil
}

// Less orders two candidates, oldest first by version, ties by identity.
func (a *Adapter) Less(x, y engine.Candidate) bool {
	if c := compareVersions(versionOf(x.Identity), versionOf(y.Identity)); c != 0 {
		return c < 0
	}
	return x.Identity < y.Identity
}

func versionOf(identity string) string {
	return identity[strings.Index(identity, at)+1:]
}

const calverRank = 2

// rank: an adopted digest is below every other version, and a calver
// version is above every other one. A digest compared as a number would be
// the newest version of all, and it is the oldest.
func rank(version string) int {
	switch {
	case adoptedDigest.MatchString(version):
		return 0
	case calver.MatchString(version):
		return calverRank
	}
	return 1
}

// compareVersions is the Java order BY_VERSION: by rank, then calver
// versions by their three numbers, all others by their text.
func compareVersions(left, right string) int {
	if l, r := rank(left), rank(right); l != r {
		return l - r
	}
	if rank(left) != calverRank {
		return strings.Compare(left, right)
	}
	l, r := strings.Split(left, "."), strings.Split(right, ".")
	for i := range l {
		if c := compareNumbers(l[i], r[i]); c != 0 {
			return c
		}
	}
	return 0
}

// compareNumbers compares two texts of digits as numbers of any length.
func compareNumbers(l, r string) int {
	l, r = strings.TrimLeft(l, "0"), strings.TrimLeft(r, "0")
	if len(l) != len(r) {
		return len(l) - len(r)
	}
	return strings.Compare(l, r)
}

// errYoung is the answer of the last check under the file's lock.
var errYoung = errors.New("the binary is inside the grace window")

// Delete removes the dead binaries: the row and the file of each together,
// in its own transaction (daemons.DeleteIf).
func (a *Adapter) Delete(ctx context.Context, plan engine.Plan, grace engine.Grace) (engine.Applied, error) {
	applied := engine.Applied{Deleted: []engine.Identity{}, Withheld: []engine.Identity{}, Errors: []string{}, Freed: []engine.Blob{}}
	for _, dead := range plan.Dead {
		if err := ctx.Err(); err != nil {
			return applied, err
		}
		identity := dead.Identity.Identity
		fail := func(err error) { applied.Errors = append(applied.Errors, identity+": "+err.Error()) }
		name, version, ok := split(identity)
		if !ok {
			fail(errors.New("not a <name>@<version> identity"))
			continue
		}
		if _, found, err := daemons.Find(ctx, a.d.DB, dead.Repository, name, version); err != nil {
			fail(err)
			continue
		} else if !found {
			applied.Errors = append(applied.Errors, identity+": no such daemon row — the store moved since planning")
			applied.AlreadyGone++
			continue
		}
		// The grace check runs under the lock of the file's row, on the
		// stamps as they are now. A version published again over bytes the
		// store already had is young by its row, whatever the file says.
		var freed engine.Blob
		deleted, err := daemons.DeleteIf(ctx, a.d, dead.Repository, name, version, func(e daemons.Entry) error {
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
			applied.Errors = append(applied.Errors, identity+": "+goneAtDelete(name, version))
			applied.AlreadyGone++
		default:
			applied.Deleted = append(applied.Deleted, dead.Identity)
			applied.Freed = append(applied.Freed, freed)
		}
	}
	return applied, nil
}

// goneAtDelete is the Java service's sentence for a binary that went
// between the read and the delete.
func goneAtDelete(name, version string) string {
	return "no such daemon binary " + name + at + version + " to collect — the store moved since the plan was computed"
}
