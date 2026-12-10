package gogc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/pins"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/settings"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gomod"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
)

// Strategy is the Java class name. The reports print it.
const Strategy = "GoModulesGcStrategy"

// Note is the Java strategy's note. The reports print it.
const Note = "go-modules collects a published version only when nothing kept still needs it (qits-3108)." +
	" Kept, in order: a version a go.mod on some repository's main requires; anything the" +
	" go.mod requirements of the kept set reach; and the newest 2 releases per module. If" +
	" the closure cannot be completed, nothing Go is collected that run; each broken version" +
	" is listed under warnings, also one that nothing keeps and that is collected."

// at separates the module path from the version. Neither can contain it.
const at = "@"

// FailClosed is the rule of every Go identity on a run whose closure could
// not be completed.
func FailClosed(identity, reason string) string {
	return "go collects nothing this run: the keep closure could not be completed at " + identity +
		" — " + reason + ". A partial closure is never a deletion, so every go identity is kept"
}

// Adapter is the facts of the type "go-modules". Make one per run.
type Adapter struct {
	d *app.Deps
	s settings.Settings
	// foreign is set only in a run of the migration (qits-3560).
	foreign *engine.Foreign
	// warnings are the broken versions of the last PinnedBy; documents
	// reads what it read.
	warnings  []engine.Warning
	documents Documents
}

// Warnings are the broken versions the last PinnedBy found (engine.Warner).
func (a *Adapter) Warnings() []engine.Warning { return a.warnings }

// Probe names the dead versions whose go.mod is broken (engine.Prober).
// They go all the same.
func (a *Adapter) Probe(ctx context.Context, dead []engine.Dead) []engine.Warning {
	out := []engine.Warning{}
	if a.documents == nil || a.foreign != nil {
		return out
	}
	for _, d := range dead {
		if ctx.Err() != nil {
			return out
		}
		if reason := Probe(a.documents, d.Identity.Identity); reason != "" {
			out = append(out, engine.Warning{
				Type: repositories.GoModules.Wire(), Repository: d.Repository, Identity: d.Identity.Identity,
				Problem: reason, Action: engine.CollectedBroken,
			})
		}
	}
	return out
}

// Migrate takes the old store's identities for this run (engine.Migrating).
// The keep closure then copies a version the old Java store holds before it
// reads its go.mod. It goes away with internal/upstream.
func (a *Adapter) Migrate(f *engine.Foreign) { a.foreign = f }

// New makes the adapter of one run.
func New(d *app.Deps, s settings.Settings) *Adapter { return &Adapter{d: d, s: s} }

var _ engine.Adapter = (*Adapter)(nil)

// Type is the repository type.
func (a *Adapter) Type() repositories.Type { return repositories.GoModules }

// repositoryNames are the repositories of this type.
func (a *Adapter) repositoryNames(ctx context.Context) ([]string, error) {
	rows, err := a.d.Queries().ListRepositories(ctx)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, row := range rows {
		if row.Type == repositories.GoModules.Key {
			names = append(names, row.Name)
		}
	}
	return names, nil
}

func identityOf(v gomod.StoredVersion) string { return v.Module + at + v.Version }

func blobsOf(v gomod.StoredVersion) []engine.Blob {
	blobs := make([]engine.Blob, 0, len(v.Files))
	for _, f := range v.Files {
		blobs = append(blobs, engine.FileBlob(f.Path, f.SHA256, f.SizeBytes, f.StoredAt))
	}
	return blobs
}

// Released: a canonical version that is no pre-release and no
// pseudo-version. The platform publishes v0.YYYYMMDD.HMMSS.
func Released(version string) bool {
	v, ok := gomod.ParseVersion(version)
	return ok && !v.IsPrerelease() && !v.IsPseudo()
}

func candidateOf(v gomod.StoredVersion) engine.Candidate {
	c := Shell(v.Repository, v.Module, v.Version)
	c.LastAccessAt, c.Blobs, c.StampedAt = v.LastAccessAt(), blobsOf(v), v.StampedAt()
	return c
}

// Shell is the identity of a version as Enumerate names it, with no blobs
// and no times: also for a version the old Java store holds (the
// migration, engine.Foreign).
func Shell(repository, module, version string) engine.Candidate {
	return engine.Candidate{
		Repository: repository,
		Identity:   module + at + version,
		// The group is the module, so two modules never spend each other's
		// "newest two" slots.
		Group:    repository + "/" + module,
		Released: Released(version),
	}
}

// Enumerate lists every version that has a stored file, also one that is not
// visible yet (a .mod without its .zip).
func (a *Adapter) Enumerate(ctx context.Context) ([]engine.Candidate, error) {
	names, err := a.repositoryNames(ctx)
	if err != nil {
		return nil, err
	}
	candidates := []engine.Candidate{}
	for _, name := range names {
		versions, err := gomod.ListVersions(ctx, a.d.DB, name)
		if err != nil {
			return nil, err
		}
		for _, v := range versions {
			candidates = append(candidates, candidateOf(v))
		}
	}
	return candidates, nil
}

// PinnedBy returns the keeps of this type: a maintenance pin first, then the
// go.mod closure of the kept set. The seeds of the closure are the engine's
// newest two releases of every module and the pinned identities.
func (a *Adapter) PinnedBy(ctx context.Context, candidates []engine.Candidate, p *pins.Pins) (engine.Pinned, error) {
	var hosted, seeds, repositoryNames []string
	seenRepository := map[string]bool{}
	for _, c := range candidates {
		hosted = append(hosted, c.Identity)
		if !seenRepository[c.Repository] {
			seenRepository[c.Repository] = true
			repositoryNames = append(repositoryNames, c.Repository)
		}
	}
	belt := engine.LastReleases(candidates, a.Less)
	for i, c := range candidates {
		if _, in := belt[i]; in {
			seeds = append(seeds, c.Identity)
		}
	}
	for _, identity := range hosted {
		if p.PinsGoCoordinate(identity) != "" {
			seeds = append(seeds, identity)
		}
	}

	// Where the go.mod of each identity is. As in the Java service, the
	// first repository that holds an identity answers for it.
	mods := map[string]gomod.File{}
	load := func() error {
		known := map[string]bool{}
		for _, name := range repositoryNames {
			versions, err := gomod.ListVersions(ctx, a.d.DB, name)
			if err != nil {
				return err
			}
			for _, v := range versions {
				identity := identityOf(v)
				if known[identity] {
					continue
				}
				known[identity] = true
				for _, f := range v.Files {
					if f.Kind == gomod.KindMod {
						mods[identity] = f
					}
				}
			}
		}
		return nil
	}
	if err := load(); err != nil {
		return nil, err
	}
	// The migration: a version the old store holds is copied here before
	// its go.mod is read.
	repositoryOf := map[string]string{}
	for _, c := range candidates {
		if _, has := repositoryOf[c.Identity]; !has {
			repositoryOf[c.Identity] = c.Repository
		}
	}
	fetched := map[string]bool{}
	var fetchFailed error
	complete := func(identity string) error {
		key := engine.Key{Repository: repositoryOf[identity], Identity: identity}
		if a.foreign == nil || a.foreign.Fetch == nil || fetched[identity] || !a.foreign.Holds(key) {
			return fetchFailed
		}
		fetched[identity] = true
		err := a.foreign.Fetch(ctx, key)
		if err == nil {
			err = load()
		}
		if err != nil && fetchFailed == nil {
			fetchFailed = fmt.Errorf("the keep closure of go stops at %s, which the old store holds: %w", identity, err)
		}
		return fetchFailed
	}
	documents := DocumentsFunc(func(identity string) ([]byte, bool, error) {
		if err := complete(identity); err != nil {
			return nil, true, err
		}
		f, ok := mods[identity]
		if !ok {
			return nil, false, nil
		}
		mod, err := a.read(f)
		return mod, true, err
	})
	reached, broken := From(seeds, hosted, documents)
	a.documents, a.warnings = documents, []engine.Warning{}
	if fetchFailed != nil {
		// The old store could not be read: nothing is known about the type.
		return nil, fetchFailed
	}

	if err := ctx.Err(); err != nil {
		return nil, err // a cancelled read is no finding about the store
	}

	if len(broken) > 0 {
		for _, b := range broken {
			a.warnings = append(a.warnings, engine.Warning{
				Type: repositories.GoModules.Wire(), Repository: repositoryOf[b.Identity], Identity: b.Identity,
				Problem: b.Reason, Action: engine.KeptWholeType(repositories.GoModules.Wire()),
			})
		}
		everything := FailClosed(broken[0].Identity, broken[0].Reason)
		return func(c engine.Candidate) string {
			if rule := p.PinsGoCoordinate(c.Identity); rule != "" {
				return rule
			}
			return everything
		}, nil
	}
	return func(c engine.Candidate) string {
		if rule := p.PinsGoCoordinate(c.Identity); rule != "" {
			return rule
		}
		return reached[c.Identity]
	}, nil
}

// read reads one go.mod from the volume, at most MaxGoModBytes.
func (a *Adapter) read(f gomod.File) ([]byte, error) {
	file, _, err := a.d.Volume.OpenFile(f.Path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	mod, err := io.ReadAll(io.LimitReader(file, MaxGoModBytes+1))
	if err != nil {
		return nil, err
	}
	if len(mod) > MaxGoModBytes {
		return nil, fmt.Errorf("blob %s is larger than %d bytes", f.SHA256, MaxGoModBytes)
	}
	return mod, nil
}

// Less orders two candidates, oldest first: by semver precedence, a version
// that does not parse below every version that does, ties by identity.
func (a *Adapter) Less(x, y engine.Candidate) bool {
	if c := compareVersions(versionOf(x.Identity), versionOf(y.Identity)); c != 0 {
		return c < 0
	}
	return x.Identity < y.Identity
}

func compareVersions(left, right string) int {
	l, okL := gomod.ParseVersion(left)
	r, okR := gomod.ParseVersion(right)
	switch {
	case okL && okR:
		return l.Compare(r)
	case okL:
		return 1
	case okR:
		return -1
	}
	return strings.Compare(left, right)
}

func versionOf(identity string) string {
	return identity[strings.LastIndex(identity, at)+1:]
}

// errGone and errYoung are the answers of the last check under the
// version's lock.
var (
	errGone  = errors.New("the version has no file any more")
	errYoung = errors.New("the version is inside the grace window")
)

// Delete removes the dead versions, each whole and in its own transaction:
// files, rows and the content hash together (gomod.DeleteVersionIf).
func (a *Adapter) Delete(ctx context.Context, plan engine.Plan, grace engine.Grace) (engine.Applied, error) {
	applied := engine.Applied{Deleted: []engine.Identity{}, Withheld: []engine.Identity{}, Errors: []string{}, Freed: []engine.Blob{}}
	// What is stored now, read once per repository.
	stored := map[string]map[string]bool{}
	for _, dead := range plan.Dead {
		if err := ctx.Err(); err != nil {
			return applied, err
		}
		now, read := stored[dead.Repository]
		if !read {
			versions, err := gomod.ListVersions(ctx, a.d.DB, dead.Repository)
			if err != nil {
				return applied, err
			}
			now = map[string]bool{}
			for _, v := range versions {
				now[identityOf(v)] = true
			}
			stored[dead.Repository] = now
		}
		if !now[dead.Identity.Identity] {
			applied.Errors = append(applied.Errors, dead.Identity.Identity+": no such go version — the store moved since planning")
			applied.AlreadyGone++
			continue
		}
		cut := strings.LastIndex(dead.Identity.Identity, at)
		module, version := dead.Identity.Identity[:cut], dead.Identity.Identity[cut+1:]
		// The grace check runs under the version's lock, on the stamps and
		// files as they are now: a file published a moment ago withholds the
		// version, and no file can arrive between the check and the delete.
		var freed []engine.Blob
		err := gomod.DeleteVersionIf(ctx, a.d, dead.Repository, module, version, func(v gomod.StoredVersion) error {
			if len(v.Files) == 0 {
				return errGone
			}
			freed = blobsOf(v)
			if grace.Holds(v.StampedAt(), freed) {
				return errYoung
			}
			return nil
		})
		switch {
		case err == nil:
			applied.Deleted = append(applied.Deleted, dead.Identity)
			applied.Freed = append(applied.Freed, freed...)
		case errors.Is(err, errYoung):
			applied.Withheld = append(applied.Withheld, dead.Identity)
		case errors.Is(err, errGone), errors.Is(err, gomod.ErrNoSuchVersion):
			applied.Errors = append(applied.Errors, dead.Identity.Identity+": "+goneAtDelete(module, version))
			applied.AlreadyGone++
		default:
			applied.Errors = append(applied.Errors, dead.Identity.Identity+": "+err.Error())
		}
	}
	return applied, nil
}

// goneAtDelete is the Java service's sentence for a version that went
// between the read and the delete.
func goneAtDelete(module, version string) string {
	return "no such go version " + module + at + version + " to collect — the store moved since the plan was computed"
}
