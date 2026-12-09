// Package sbomgc is the garbage collection adapter of the SBOM repositories
// (SbomGcAdapter; java-surface.md, section 17.2.6).
//
// One stored document is one identity,
// "<packageType>/<packageName>@<version>": the release it describes. A
// package name may hold "@", "/" and ":" itself; a version holds none of
// them, so the type ends at the first "/" and the version starts after the
// last "@". A calver document is a release; any other document is a working
// artifact.
//
// The type's own keep rule: a calver document stays as long as the artifact
// it describes is stored here. The sweep plans this type last, after the
// artifact types deleted their identities, so the adapter reads what is
// stored inside PinnedBy and never earlier.
package sbomgc

import (
	"context"
	"errors"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/daemons"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/pins"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/settings"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gomod"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/maven"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/npm"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/oci"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/sbom"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

// Strategy is the Java class name. It is on the wire.
const Strategy = "SbomGcStrategy"

// Note is the strategy's note in the reports. The Java strategy has none.
const Note = ""

// KeptArtifactPresent is the rule of a document whose artifact is still
// stored. It is on the wire.
const KeptArtifactPresent = "the artifact this bill of materials describes is still in this store — a document lives as long as its release does, so a consumer of a kept jar, tarball, image or binary can always read what is in it"

// Java's two sentences for a document that is no longer there.
const (
	goneSincePlanning = "no such sbom row — the store moved since planning"
	goneAtDelete      = " to collect — the store moved since the plan was computed"
)

var (
	calver    = regexp.MustCompile(`^\d{4}\.\d{1,4}\.\d+$`)
	goRelease = regexp.MustCompile(`^v0\.(\d{4})(\d{4})\.(\d+)$`)
)

// Adapter implements engine.Adapter for the SBOMS type. Make one per run.
type Adapter struct {
	d *app.Deps
	s settings.Settings
}

// New returns the adapter of one run.
func New(d *app.Deps, s settings.Settings) *Adapter { return &Adapter{d: d, s: s} }

// Type is repositories.SBOMs.
func (a *Adapter) Type() repositories.Type { return repositories.SBOMs }

// Enumerate lists one candidate per stored document.
func (a *Adapter) Enumerate(ctx context.Context) ([]engine.Candidate, error) {
	rows, err := a.d.Queries().ListRepositories(ctx)
	if err != nil {
		return nil, err
	}
	out := []engine.Candidate{}
	for _, repository := range rows {
		if repository.Type != repositories.SBOMs.Key {
			continue
		}
		entries, err := sbom.List(ctx, a.d.DB, repository.Name)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			last := e.CreatedAt
			if e.AccessedAt != nil && e.AccessedAt.After(last) {
				last = *e.AccessedAt
			}
			c := Shell(e.Repository, e.PackageType, e.PackageName, e.Version)
			c.LastAccessAt, c.StampedAt = last, e.CreatedAt
			c.Blobs = []engine.Blob{engine.FileBlob(e.Path, e.SHA256, e.SizeBytes, e.StoredAt)}
			out = append(out, c)
		}
	}
	return out, nil
}

// Shell is the identity of a document as Enumerate names it, with no blobs
// and no times: also for a document the old Java store holds (the
// migration, engine.Foreign).
func Shell(repository, packageType, packageName, version string) engine.Candidate {
	return engine.Candidate{
		Repository: repository,
		Identity:   packageType + "/" + packageName + "@" + version,
		// The newest-2 rule counts per package: every artifact of the
		// platform publishes into the one repository.
		Group:    repository + "/" + packageType + "/" + packageName,
		Released: calver.MatchString(version),
	}
}

// PackageOf is the SBOM package of an artifact: the reverse of the lookup
// in presence.versions, kept beside it. name is groupId:artifactId, the npm
// package, the image without its repository, the daemon, or the Go module.
// ok is false for a type with no SBOMs and for a Go module outside prefix.
func PackageOf(t repositories.Type, repository, name, goPrefix string) (packageType, packageName string, ok bool) {
	switch t.Key {
	case repositories.MavenPackages.Key:
		return "maven", name, true
	case repositories.NPMPackages.Key:
		return "npm", name, true
	case repositories.OCIImages.Key:
		return "docker", repository + "/" + name, true
	case repositories.DaemonBinaries.Key:
		return "daemon", name, true
	case repositories.GoModules.Key:
		if rest, under := strings.CutPrefix(name, goPrefix+"/"); under && goPrefix != "" {
			return "go", rest, true
		}
	}
	return "", "", false
}

// split cuts an identity: the type ends at the first "/", the version
// starts after the last "@", the name is between them.
func split(identity string) (packageType, packageName, version string, ok bool) {
	slash, at := strings.Index(identity, "/"), strings.LastIndex(identity, "@")
	if slash < 0 || at < slash {
		return "", "", "", false
	}
	return identity[:slash], identity[slash+1 : at], identity[at+1:], true
}

func versionOf(identity string) string { return identity[strings.LastIndex(identity, "@")+1:] }

// PinnedBy keeps every calver document whose described artifact is stored
// now. It reads what is stored once, for all candidates. A document that is
// not calver is never asked. An error while reading is returned: "could not
// read" is never taken as "not stored".
func (a *Adapter) PinnedBy(ctx context.Context, candidates []engine.Candidate, _ *pins.Pins) (engine.Pinned, error) {
	wanted := map[string]struct{}{}
	for _, c := range candidates {
		if !c.Released {
			continue
		}
		if packageType, packageName, _, ok := split(c.Identity); ok {
			wanted[packageType+"/"+packageName] = struct{}{}
		}
	}
	if len(wanted) == 0 {
		return engine.None, nil
	}
	stores, err := a.d.Queries().ListRepositories(ctx)
	if err != nil {
		return nil, err
	}
	reader := &presence{d: a.d, prefix: a.s.GoModulePrefix, stores: stores, goVersions: map[string][]gomod.StoredVersion{}}
	described := make([]string, 0, len(wanted))
	for key := range wanted {
		described = append(described, key)
	}
	sort.Strings(described)
	present := map[string]struct{}{}
	for _, key := range described {
		packageType, packageName, _ := strings.Cut(key, "/")
		versions, err := reader.versions(ctx, packageType, packageName)
		if err != nil {
			return nil, err
		}
		for _, v := range versions {
			present[key+"@"+v] = struct{}{}
		}
	}
	return func(c engine.Candidate) string {
		if !c.Released {
			return ""
		}
		if _, ok := present[c.Identity]; ok {
			return KeptArtifactPresent
		}
		return ""
	}, nil
}

// presence reads which versions of an artifact are stored, across every
// repository of the artifact's type (SbomGcAdapter.presentVersions).
type presence struct {
	d      *app.Deps
	prefix string
	stores []store.Repository
	// goVersions holds the versions of a Go repository, read once per run.
	goVersions map[string][]gomod.StoredVersion
}

func (p *presence) named(t repositories.Type) []string {
	var names []string
	for _, s := range p.stores {
		if s.Type == t.Key {
			names = append(names, s.Name)
		}
	}
	return names
}

func (p *presence) versions(ctx context.Context, packageType, packageName string) ([]string, error) {
	var out []string
	switch packageType {
	case "maven":
		// The name is groupId:artifactId. The version is the version
		// directory: 1.0-SNAPSHOT, never a timestamped value.
		groupID, artifactID, ok := strings.Cut(packageName, ":")
		if !ok {
			return nil, nil
		}
		for _, repository := range p.named(repositories.MavenPackages) {
			stored, err := maven.ListArtifactFiles(ctx, p.d.DB, repository, groupID, artifactID)
			if err != nil {
				return nil, err
			}
			for _, f := range stored {
				if f.Parsed && f.GroupID == groupID && f.ArtifactID == artifactID {
					out = append(out, f.Version)
				}
			}
		}
	case "npm":
		for _, repository := range p.named(repositories.NPMPackages) {
			stored, err := npm.Versions(ctx, p.d.DB, repository, packageName)
			if err != nil {
				return nil, err
			}
			for _, v := range stored {
				out = append(out, v.Version)
			}
		}
	case "docker":
		// The name is <repository>/<image>; the tag is the version.
		repository, image, ok := strings.Cut(packageName, "/")
		if !ok {
			return nil, nil
		}
		for _, name := range p.named(repositories.OCIImages) {
			if name != repository {
				continue
			}
			registry, err := oci.For(p.d)
			if err != nil {
				return nil, err
			}
			tags, err := registry.Tags(ctx, repository, image)
			if err != nil {
				return nil, err
			}
			for _, t := range tags {
				out = append(out, t.Tag)
			}
		}
	case "daemon":
		for _, repository := range p.named(repositories.DaemonBinaries) {
			stored, err := daemons.Versions(ctx, p.d.DB, repository, packageName)
			if err != nil {
				return nil, err
			}
			for _, e := range stored {
				out = append(out, e.Version)
			}
		}
	case "go":
		// The name is the module path below the platform prefix. Without
		// the prefix no module can be named, so nothing is present.
		if p.prefix == "" {
			return nil, nil
		}
		module := p.prefix + "/" + packageName
		for _, repository := range p.named(repositories.GoModules) {
			stored, ok := p.goVersions[repository]
			if !ok {
				var err error
				if stored, err = gomod.ListVersions(ctx, p.d.DB, repository); err != nil {
					return nil, err
				}
				p.goVersions[repository] = stored
			}
			for _, v := range stored {
				if v.Module != module {
					continue
				}
				if version, ok := CalverOf(v.Version); ok {
					out = append(out, version)
				}
			}
		}
	default:
		// A type no store here holds: nothing can be present.
	}
	return out, nil
}

// CalverOf turns a Go release version into the calver it was published
// from: v0.20261204.81632 is 2026.1204.81632, v0.20260906.1 is 2026.906.1.
// ok is false for any other version.
func CalverOf(goVersion string) (version string, ok bool) {
	m := goRelease.FindStringSubmatch(goVersion)
	if m == nil {
		return "", false
	}
	monthDay, _ := strconv.Atoi(m[2])
	return m[1] + "." + strconv.Itoa(monthDay) + "." + m[3], true
}

// Less orders two documents, oldest first: as the docs type does. Every
// calver version is newer than any other version; two calver versions
// compare by their numbers; two other versions compare by last read, never
// by their text. Ties compare by identity.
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

// Delete removes the dead documents of the plan, each with its file,
// through sbom.Delete.
func (a *Adapter) Delete(ctx context.Context, plan engine.Plan, grace engine.Grace) (engine.Applied, error) {
	applied := engine.Applied{Deleted: []engine.Identity{}, Withheld: []engine.Identity{}, Errors: []string{}, Freed: []engine.Blob{}}
	for _, dead := range plan.Dead {
		if err := ctx.Err(); err != nil {
			return applied, err
		}
		a.deleteOne(ctx, dead, grace, &applied)
	}
	return applied, nil
}

func (a *Adapter) deleteOne(ctx context.Context, dead engine.Dead, grace engine.Grace, applied *engine.Applied) {
	identity := dead.Identity.Identity
	line := func(message string) { applied.Errors = append(applied.Errors, identity+": "+message) }
	packageType, packageName, version, ok := split(identity)
	if !ok {
		line("not an sbom identity (<type>/<name>@<version>)")
		return
	}
	// The SBOM API reads and deletes in the one repository its routes
	// serve. A document of another repository stays.
	if dead.Repository != sbom.Repository {
		line("the sbom store deletes only in the repository '" + sbom.Repository + "', not in '" + dead.Repository + "'")
		return
	}
	// Read the document again: the store may have moved since the plan.
	entry, found, err := sbom.Find(ctx, a.d.DB, packageType, packageName, version)
	if err != nil {
		line(err.Error())
		return
	}
	var file store.StoredFile
	if found {
		file, err = a.d.Files.Get(ctx, entry.Path)
		if errors.Is(err, files.ErrNotFound) {
			found = false // the file row takes the document row with it
		} else if err != nil {
			line(err.Error())
			return
		}
	}
	if !found {
		line(goneSincePlanning)
		applied.AlreadyGone++
		return
	}
	blob := engine.FileBlob(file.Path, file.Sha256, file.SizeBytes, file.StoredAt.Time)
	// A young document or a young file withholds the document.
	if grace.Holds(entry.CreatedAt, []engine.Blob{blob}) {
		applied.Withheld = append(applied.Withheld, dead.Identity)
		return
	}
	there, err := sbom.Delete(ctx, a.d, packageType, packageName, version)
	if err != nil {
		line(err.Error())
		return
	}
	if !there {
		line("no such sbom document " + packageType + "/" + packageName + "@" + version + goneAtDelete)
		applied.AlreadyGone++
		return
	}
	applied.Deleted = append(applied.Deleted, dead.Identity)
	applied.Freed = append(applied.Freed, blob)
}
