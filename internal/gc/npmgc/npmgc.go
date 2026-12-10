// Package npmgc is the garbage collection adapter of the npm-packages
// repositories (NpmPackagesGcAdapter, NpmKeepClosure; java-surface.md,
// sections 17.2.2 and 17.3.2).
//
// One published version is one identity, "<package>@<version>". A release
// is a version that is strict semver and has no prerelease part. A
// prerelease (1.2.3-main.gabc1234) or a version that is not semver is never
// a release.
//
// A version is kept, in this order, by: a manifest pin (a lockfile on some
// repository's main resolves to it), an edge of the keep closure (a kept
// version needs it to install: closure.go), a dist-tag that names it. The
// engine adds the digest pins and the newest two releases of each package.
// If the closure cannot be finished — a version it reaches has a manifest
// or SBOM that cannot be read — every npm identity is kept that run, and
// each broken version is a warning. A broken version that nothing keeps is
// collected as dead, and is a warning too.
//
// A version is deleted through npm.Delete only. That leaves the tombstone,
// so the name can be published again only with the same bytes.
package npmgc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/pins"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/settings"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/npm"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/sbom"
)

// Strategy is the Java class name. It is on the wire.
const Strategy = "NpmPackagesGcStrategy"

// Note is the strategy's note in the reports (NpmPackagesGcStrategy.NOTE).
// It is on the wire.
const Note = "npm-packages collects a published version only when nothing kept still needs it (qits-740)." +
	" Kept, in order: a version a manifest on some repository's main pins — lockfiles reached" +
	" through a service's frontend submodule gitlink included; anything the closure of the" +
	" kept set reaches through dependencies, peerDependencies and optionalDependencies" +
	" ranges or a stored SBOM; anything a dist-tag names; and the newest 2 releases per" +
	" package. If the closure cannot be completed, nothing npm is collected that run; each" +
	" broken version is listed under warnings, also one that nothing keeps and that is" +
	" collected. See" +
	" NpmPackagesGcAdapter for why releases were kept forever from 2026-09-05 until then."

// sbomPackageType is the SBOM store's package type of an npm package.
const sbomPackageType = "npm"

// goneSincePlanning is Java's sentence for a version that has no row at
// delete time. It is on the wire.
const goneSincePlanning = "no such version row — the store moved since planning"

// failClosed is the rule of every npm identity on a run whose closure could
// not be finished.
func failClosed(coordinate, reason string) string {
	return "npm collects nothing this run: " + coordinate + ": " + reason +
		". A partial closure is never a deletion, so every npm identity is kept"
}

// keptByDistTag names the tag, so a reader sees which pointer kept a version.
func keptByDistTag(tag string) string {
	return "the " + tag + " dist-tag names this version"
}

// Adapter implements engine.Adapter for the NPM_PACKAGES type. Make one per run.
type Adapter struct {
	d *app.Deps
	s settings.Settings
	// foreign is set only in a run of the migration (migrating.go).
	foreign *engine.Foreign
	// warnings are the broken versions of the last PinnedBy, and read the
	// documents it read.
	warnings []engine.Warning
	read     *storeDocuments
}

// Warnings are the broken versions the last PinnedBy found (engine.Warner).
func (a *Adapter) Warnings() []engine.Warning { return a.warnings }

// Probe names the dead versions whose documents are broken
// (engine.Prober). They go all the same.
func (a *Adapter) Probe(_ context.Context, dead []engine.Dead) []engine.Warning {
	out := []engine.Warning{}
	if a.read == nil || a.foreign != nil {
		return out
	}
	for _, d := range dead {
		if reason := Probe(a.read, d.Identity.Identity); reason != "" {
			out = append(out, engine.Warning{
				Type: repositories.NPMPackages.Wire(), Repository: d.Repository, Identity: d.Identity.Identity,
				Problem: reason, Action: engine.CollectedBroken,
			})
		}
	}
	return out
}

// New returns the adapter of one run.
func New(d *app.Deps, s settings.Settings) *Adapter { return &Adapter{d: d, s: s} }

// Type is repositories.NPMPackages.
func (a *Adapter) Type() repositories.Type { return repositories.NPMPackages }

// Enumerate lists one candidate per published version of every npm-packages
// repository. Only repositories of that type: the filter must stay.
func (a *Adapter) Enumerate(ctx context.Context) ([]engine.Candidate, error) {
	rows, err := a.d.Queries().ListRepositories(ctx)
	if err != nil {
		return nil, err
	}
	out := []engine.Candidate{}
	for _, repository := range rows {
		if repository.Type != repositories.NPMPackages.Key {
			continue
		}
		versions, err := npm.RepositoryVersions(ctx, a.d.DB, repository.Name)
		if err != nil {
			return nil, err
		}
		for _, v := range versions {
			out = append(out, candidateOf(v))
		}
	}
	return out, nil
}

func candidateOf(v npm.Version) engine.Candidate {
	// The publish counts as the first read.
	last := v.PublishedAt
	if v.AccessedAt != nil && v.AccessedAt.After(last) {
		last = *v.AccessedAt
	}
	c := Shell(v.Repository, v.Package, v.Version)
	c.LastAccessAt, c.Blobs, c.StampedAt = last, blobsOf(v), v.PublishedAt
	return c
}

// Shell is the identity of a version as Enumerate names it, with no blobs
// and no times: also for a version the old Java store holds (the
// migration, engine.Foreign).
func Shell(repository, packageName, version string) engine.Candidate {
	parsed, semver := parseVersion(version)
	return engine.Candidate{
		Repository: repository,
		Identity:   packageName + "@" + version,
		// The newest-2 rule counts per package of one repository: two
		// packages must not use each other's places.
		Group:    repository + "/" + packageName,
		Released: semver && !parsed.isPrerelease(),
	}
}

// blobsOf is the one file of a version: its tarball.
func blobsOf(v npm.Version) []engine.Blob {
	return []engine.Blob{engine.FileBlob(v.TarballPath, v.SHA256, v.SizeBytes, v.StoredAt)}
}

// PinnedBy returns the keeps of the type, in Java's order: the manifest pin,
// the closure edge, the dist-tag.
//
// The dist-tags are read once per run, not per candidate: a plan judged
// against two readings could condemn a version that the second reading had
// just tagged. The closure is computed once, here. Its seeds are the pinned
// and the tagged versions and the engine's own newest-2 answer
// (engine.LastReleases), so the seeds and the engine's rule cannot differ.
func (a *Adapter) PinnedBy(ctx context.Context, candidates []engine.Candidate, p *pins.Pins) (engine.Pinned, error) {
	// tagged: "<repository>/<package>@<version>" -> the first tag that names it.
	tagged := map[string]string{}
	// tagsByPackage: package -> tag -> version. The closure asks it; with
	// two npm repositories the first one's tag wins, as in Java.
	tagsByPackage := map[string]map[string]string{}
	groups := map[string]struct{}{}
	var repositoriesSeen []string
	seen := map[string]struct{}{}
	for _, c := range candidates {
		groups[c.Group] = struct{}{}
		if _, had := seen[c.Repository]; !had {
			seen[c.Repository] = struct{}{}
			repositoriesSeen = append(repositoriesSeen, c.Repository)
		}
	}
	for _, repository := range repositoriesSeen {
		tags, err := npm.RepositoryDistTags(ctx, a.d.DB, repository)
		if err != nil {
			return nil, err
		}
		for _, tag := range tags {
			group := repository + "/" + tag.Package
			if _, listed := groups[group]; !listed {
				continue // a package with no version here: Java does not read its tags
			}
			if _, had := tagged[group+"@"+tag.Version]; !had {
				tagged[group+"@"+tag.Version] = tag.Tag
			}
			byTag := tagsByPackage[tag.Package]
			if byTag == nil {
				byTag = map[string]string{}
				tagsByPackage[tag.Package] = byTag
			}
			if _, had := byTag[tag.Tag]; !had {
				byTag[tag.Tag] = tag.Version
			}
		}
	}
	// The migration: the dist-tags of the old store, after the local ones,
	// so a tag that was moved here stays where it points.
	a.foreignTags(candidates, tagged, tagsByPackage)
	tagOf := func(c engine.Candidate) (string, bool) {
		tag, ok := tagged[c.Group+"@"+versionPart(c.Identity)]
		return tag, ok
	}

	hosted := make([]string, 0, len(candidates))
	repositoryOf := map[string]string{}
	var seeds []string
	for _, c := range candidates {
		hosted = append(hosted, c.Identity)
		if _, had := repositoryOf[c.Identity]; !had {
			repositoryOf[c.Identity] = c.Repository
		}
		if _, isTagged := tagOf(c); isTagged || p.PinsNpmCoordinate(c.Identity) != "" {
			seeds = append(seeds, c.Identity)
		}
	}
	for i := range engine.LastReleases(candidates, a.Less) {
		seeds = append(seeds, candidates[i].Identity)
	}

	documents, err := a.documents(ctx, repositoryOf, tagsByPackage)
	if err != nil {
		return nil, err
	}
	closed, gap := Closure(seeds, hosted, documents)
	a.read = documents
	if err := ctx.Err(); err != nil {
		return nil, err // a cancelled read is no finding about the store
	}
	if err := documents.migration.failed(); err != nil {
		// The old store could not be read: nothing is known about the type.
		return nil, err
	}

	a.warnings = []engine.Warning{}
	for _, b := range closed.Broken {
		a.warnings = append(a.warnings, engine.Warning{
			Type: repositories.NPMPackages.Wire(), Repository: repositoryOf[b.Coordinate], Identity: b.Coordinate,
			Problem: b.Reason, Action: engine.KeptWholeType(repositories.NPMPackages.Wire()),
		})
	}
	if gap != nil {
		a.warnings = append(a.warnings, engine.Warning{
			Type: repositories.NPMPackages.Wire(), Identity: gap.Coordinate,
			Problem: gap.Reason, Action: engine.KeptWholeType(repositories.NPMPackages.Wire()),
		})
	} else if len(closed.Broken) > 0 {
		gap = &closed.Broken[0]
	}
	if gap != nil {
		everything := failClosed(gap.Coordinate, gap.Reason)
		return func(c engine.Candidate) string {
			if byManifest := p.PinsNpmCoordinate(c.Identity); byManifest != "" {
				return byManifest
			}
			return everything
		}, nil
	}
	return func(c engine.Candidate) string {
		if byManifest := p.PinsNpmCoordinate(c.Identity); byManifest != "" {
			return byManifest
		}
		if byClosure, ok := closed.Reached[c.Identity]; ok {
			return byClosure
		}
		if tag, ok := tagOf(c); ok {
			return keptByDistTag(tag)
		}
		return ""
	}, nil
}

// storeDocuments is the closure's view of this store: a version's manifest
// as published, its npm SBOM in any sboms repository, and the dist-tags the
// run already read.
type storeDocuments struct {
	ctx           context.Context
	d             *app.Deps
	repositoryOf  map[string]string
	tagsByPackage map[string]map[string]string
	sboms         map[string]sbom.Entry
	// The migration (migrating.go): nil outside it.
	migration *migration
}

// tooLarge has the text of the Java exception: the reason sentence quotes it.
func tooLarge(what string) error {
	return errors.New("java.io.IOException: " + what + " is larger than " + strconv.Itoa(MaxDocumentBytes) + " bytes")
}

// documents lists the npm SBOMs once. A manifest and an SBOM are read only
// when the walk reaches the version.
func (a *Adapter) documents(ctx context.Context, repositoryOf map[string]string, tagsByPackage map[string]map[string]string) (*storeDocuments, error) {
	docs := &storeDocuments{ctx: ctx, d: a.d, repositoryOf: repositoryOf, tagsByPackage: tagsByPackage, sboms: map[string]sbom.Entry{}}
	if a.foreign != nil && a.foreign.Fetch != nil {
		docs.migration = &migration{foreign: a.foreign, done: map[string]bool{}}
	}
	if err := docs.loadSBOMs(); err != nil {
		return nil, err
	}
	return docs, nil
}

// loadSBOMs lists every npm SBOM.
func (s *storeDocuments) loadSBOMs() error {
	rows, err := s.d.Queries().ListRepositories(s.ctx)
	if err != nil {
		return err
	}
	for _, repository := range rows {
		if repository.Type != repositories.SBOMs.Key {
			continue
		}
		entries, err := sbom.List(s.ctx, s.d.DB, repository.Name)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if e.PackageType != sbomPackageType {
				continue
			}
			if _, had := s.sboms[e.PackageName+"@"+e.Version]; !had {
				s.sboms[e.PackageName+"@"+e.Version] = e
			}
		}
	}
	return nil
}

func (s *storeDocuments) Manifest(coordinate string) ([]byte, error) {
	repository, ok := s.repositoryOf[coordinate]
	if !ok {
		return nil, nil
	}
	if err := s.complete(coordinate); err != nil {
		return nil, err
	}
	manifest, err := npm.Manifest(s.ctx, s.d.DB, repository, packagePart(coordinate), versionPart(coordinate))
	if errors.Is(err, npm.ErrNoSuchVersion) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(manifest) > MaxDocumentBytes {
		return nil, tooLarge("manifest")
	}
	if manifest == nil {
		manifest = []byte{} // an empty manifest is one that does not parse, not a missing one
	}
	return manifest, nil
}

func (s *storeDocuments) SBOM(coordinate string) ([]byte, error) {
	if err := s.complete(coordinate); err != nil {
		return nil, err
	}
	entry, ok := s.sboms[coordinate]
	if !ok {
		return nil, nil
	}
	f, err := sbom.Open(s.d, entry)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	read, err := io.ReadAll(io.LimitReader(f, MaxDocumentBytes+1))
	if err != nil {
		return nil, err
	}
	if len(read) > MaxDocumentBytes {
		return nil, tooLarge("blob " + entry.SHA256)
	}
	if read == nil {
		read = []byte{}
	}
	return read, nil
}

func (s *storeDocuments) DistTag(packageName, tag string) (string, bool) {
	version, ok := s.tagsByPackage[packageName][tag]
	return version, ok
}

// Less orders two versions, oldest first, by semver precedence and not by
// publish time: 2026.801.85149 is newer than 2026.801.63140 whichever came
// first. A version that is not semver is below every version that is, so it
// can never take a release's place. Ties compare by identity.
func (a *Adapter) Less(left, right engine.Candidate) bool {
	if c := byPrecedence(versionPart(left.Identity), versionPart(right.Identity)); c != 0 {
		return c < 0
	}
	return javaCompare(left.Identity, right.Identity) < 0
}

// Delete removes the dead versions of the plan through npm.Delete, one
// version per call.
//
// npm.Delete does this in one transaction, under the package's lock: it
// refuses a version a dist-tag names, writes the tombstone, and deletes the
// content hash, the version row and the tarball's stored_file row. It
// removes the tarball file after the commit. So a sweep that dies between
// two versions leaves every version whole. If only the file removal fails,
// the rows are gone and a file with no row stays; it is reported as an
// error line here and the next publish of that path replaces it.
func (a *Adapter) Delete(ctx context.Context, plan engine.Plan, grace engine.Grace) (engine.Applied, error) {
	applied := engine.Applied{Deleted: []engine.Identity{}, Withheld: []engine.Identity{}, Errors: []string{}, Freed: []engine.Blob{}}
	for _, dead := range plan.Dead {
		if err := ctx.Err(); err != nil {
			return applied, err
		}
		// A scoped package starts with "@", so the last "@" is the
		// separator. A version holds none.
		at := strings.LastIndex(dead.Identity.Identity, "@")
		if at < 0 {
			applied.Errors = append(applied.Errors, dead.Identity.Identity+": not an npm identity")
			continue
		}
		packageName, version := dead.Identity.Identity[:at], dead.Identity.Identity[at+1:]

		row, found, err := a.find(ctx, dead.Repository, packageName, version)
		if err != nil {
			applied.Errors = append(applied.Errors, dead.Identity.Identity+": "+err.Error())
			continue
		}
		if !found {
			applied.Errors = append(applied.Errors, dead.Identity.Identity+": "+goneSincePlanning)
			applied.AlreadyGone++
			continue
		}
		// Young when the version's stamp is, or its tarball is. Both are
		// read now, not taken from the plan.
		blobs := blobsOf(row)
		if grace.Holds(row.PublishedAt, blobs) {
			applied.Withheld = append(applied.Withheld, dead.Identity)
			continue
		}
		err = npm.Delete(ctx, a.d, dead.Repository, packageName, version)
		var tagged *npm.TaggedError
		switch {
		case err == nil:
			applied.Deleted = append(applied.Deleted, dead.Identity)
			applied.Freed = append(applied.Freed, blobs...)
		case errors.Is(err, npm.ErrNoSuchVersion):
			// It went between the read above and the delete. Java's sentence.
			applied.Errors = append(applied.Errors, fmt.Sprintf("%s: no such version %s@%s to collect", dead.Identity.Identity, packageName, version))
			applied.AlreadyGone++
		case errors.As(err, &tagged):
			// A dist-tag was put on it after the plan. Nothing was deleted.
			applied.Errors = append(applied.Errors, dead.Identity.Identity+": "+tagged.Error())
			applied.StillReferenced++
		default:
			applied.Errors = append(applied.Errors, dead.Identity.Identity+": "+err.Error())
		}
	}
	return applied, nil
}

// find reads one version as it is now.
func (a *Adapter) find(ctx context.Context, repository, packageName, version string) (npm.Version, bool, error) {
	versions, err := npm.Versions(ctx, a.d.DB, repository, packageName)
	if err != nil {
		return npm.Version{}, false, err
	}
	for _, v := range versions {
		if v.Version == version {
			return v, true, nil
		}
	}
	return npm.Version{}, false, nil
}
