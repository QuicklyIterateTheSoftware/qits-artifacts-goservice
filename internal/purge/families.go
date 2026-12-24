package purge

import (
	"context"
	"fmt"
	"sort"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/contenthash"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/docs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/pins"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/maven"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/npm"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/oci"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/releaseorigin"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/sbom"
)

// Step 2 of the match and the deletes, per family. A port of the Java
// ApplicationPurge. Every list is read from the rows that stand now, so a
// second call finds nothing. Every delete goes through the family's Go
// API, which removes a file with its row.

// run is one purge call.
type run struct {
	d       *app.Deps
	targets targets
	// grace is the GC grace period, for oci.Collect.
	grace time.Duration
	// pins are the maintenance dependency pins: a version they name stays.
	pins    *pins.Pins
	removed []Package
}

// all purges the five families in the Java service's order; the
// repositories of a type in name order. The first error ends the call.
func (p *run) all(ctx context.Context) error {
	rows, err := p.d.Queries().ListRepositories(ctx)
	if err != nil {
		return err
	}
	namesOf := func(t repositories.Type) []string {
		var names []string
		for _, row := range rows {
			if row.Type == t.Key {
				names = append(names, row.Name)
			}
		}
		sort.Strings(names)
		return names
	}
	images := namesOf(repositories.OCIImages)
	for _, repository := range namesOf(repositories.Docs) {
		if err := p.docs(ctx, repository); err != nil {
			return fmt.Errorf("docs %s: %w", repository, err)
		}
	}
	for _, repository := range namesOf(repositories.MavenPackages) {
		if err := p.maven(ctx, repository); err != nil {
			return fmt.Errorf("maven %s: %w", repository, err)
		}
	}
	for _, repository := range namesOf(repositories.NPMPackages) {
		if err := p.npm(ctx, repository); err != nil {
			return fmt.Errorf("npm %s: %w", repository, err)
		}
	}
	for _, repository := range images {
		if err := p.image(ctx, repository); err != nil {
			return fmt.Errorf("oci %s: %w", repository, err)
		}
	}
	for _, repository := range namesOf(repositories.SBOMs) {
		if err := p.sboms(ctx, repository, images); err != nil {
			return fmt.Errorf("sbom %s: %w", repository, err)
		}
	}
	return nil
}

// add reports a package, when something of it went.
func (p *run) add(family, repository, name string, versions []string) {
	if len(versions) == 0 {
		return
	}
	sort.Strings(versions)
	p.removed = append(p.removed, Package{Type: family, Repository: repository, Name: name, Versions: versions})
}

// goes says whether a candidate version goes: its recorded publisher is a
// repository the request names, in the project the request names. recorded is
// false when no publisher is known; the version then stays, and the log says
// so. The same for a publisher whose project is not known: another project may
// have a repository of that name. These are the cases a person may want to
// finish by hand. Another repository's or another project's version stays
// without a word.
func (p *run) goes(packageType, name, version string, publisher releaseorigin.Publisher, recorded bool) bool {
	if !recorded {
		p.d.Log.Warn(fmt.Sprintf("application purge of %s keeps %s %s %s: no publisher is recorded for it",
			p.targets.application, packageType, name, version))
		return false
	}
	if !p.targets.repositories[publisher.Repository] {
		return false
	}
	if publisher.Project == "" {
		p.d.Log.Warn(fmt.Sprintf("application purge of %s keeps %s %s %s: no project is recorded for its publisher %s",
			p.targets.application, packageType, name, version, publisher.Repository))
		return false
	}
	if publisher.Project != p.targets.project {
		return false
	}
	if why := p.pinned(packageType, name, version); why != "" {
		p.d.Log.Warn(fmt.Sprintf("application purge of %s keeps %s %s %s: %s",
			p.targets.application, packageType, name, version, why))
		return false
	}
	return true
}

// pinned is the rule sentence of a dependency pin that names the version,
// or "". The coordinates are spelled as the GC's adapters spell them: maven
// "g:a:v", npm "name@version", docker "<repository>/<image>:<tag>". An SBOM
// is asked by the type and name of the package it describes, so the SBOM of
// a pinned version stays with it.
func (p *run) pinned(packageType, name, version string) string {
	if p.pins == nil {
		return ""
	}
	switch packageType {
	case mavenOrigin:
		return p.pins.PinsMavenCoordinate(name + ":" + version)
	case npmOrigin:
		return p.pins.PinsNpmCoordinate(name + "@" + version)
	case dockerOrigin:
		return p.pins.PinsManifestImage(name, version)
	case "daemon":
		return p.pins.PinsCarriedDaemon(name + "@" + version)
	case "go":
		return p.pins.PinsGoCoordinate(name + "@" + version)
	}
	return ""
}

// sortedKeys returns the keys of a set in byte order.
func sortedKeys[V any](set map[string]V) []string {
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// --- docs ---

// docs removes the versions a named repository published, of every site
// @<scope>/<A> or @<scope>/<R>, and of every site that has a version
// published from a named repository (its git.repository.name metadata).
// Who published a version is docsPublisher's answer.
func (p *run) docs(ctx context.Context, repository string) error {
	all, err := docs.Versions(ctx, p.d.DB, repository)
	if err != nil {
		return err
	}
	bySite := map[string][]docs.Version{}
	candidates := map[string]bool{}
	for _, v := range all {
		bySite[v.Name] = append(bySite[v.Name], v)
		if p.targets.namesSite(v.Name) {
			candidates[v.Name] = true
		}
		if source, has := v.Meta[docs.MetaRepository]; has && p.targets.repositories[source] {
			candidates[v.Name] = true
		}
	}
	for _, site := range sortedKeys(candidates) {
		origins, err := releaseorigin.Publishers(ctx, p.d.DB, docsOrigin, site)
		if err != nil {
			return err
		}
		var going []string
		for _, v := range bySite[site] {
			publisher, recorded := docsPublisher(v.Meta, origins, v.Version)
			if p.goes(docsOrigin, site, v.Version, publisher, recorded) {
				going = append(going, v.Version)
			}
		}
		sort.Strings(going)
		var gone []string
		for _, version := range going {
			was, err := docs.Delete(ctx, p.d, repository, site, version)
			if err != nil {
				p.add("docs", repository, site, gone)
				return fmt.Errorf("%s %s: %w", site, version, err)
			}
			if was {
				gone = append(gone, version)
			}
		}
		p.add("docs", repository, site, gone)
	}
	return nil
}

// docsPublisher is the publisher of one docs version. The repository in the
// metadata travelled with the bundle, so it wins over release_origin. Its
// project is in the metadata too; an older bundle has none, and then
// release_origin says it, but only a row that names the same repository.
func docsPublisher(meta map[string]string, origins map[string]releaseorigin.Publisher, version string) (_ releaseorigin.Publisher, recorded bool) {
	origin, has := origins[version]
	repository, named := meta[docs.MetaRepository]
	if !named {
		return origin, has
	}
	publisher := releaseorigin.Publisher{Repository: repository, Project: meta[docs.MetaProject]}
	if publisher.Project == "" && has && origin.Repository == repository {
		publisher.Project = origin.Project
	}
	return publisher, true
}

// --- maven ---

// mavenCandidate is one candidate artifact: its files by version
// directory, its artifact-level files, and the versions with a content hash.
type mavenCandidate struct {
	pathsByVersion map[string][]string
	artifactLevel  []string
	hashed         map[string]bool
}

// maven removes the versions a named repository published, of the
// candidate artifacts of the platform's group. A version is the version
// directory (1.0-SNAPSHOT as a whole). A content hash can outlive its
// files; it is judged by its own version's publisher all the same. The
// artifact-level files go only when every version directory goes.
func (p *run) maven(ctx context.Context, repository string) error {
	byArtifact := map[string]*mavenCandidate{}
	candidate := func(artifactID string) *mavenCandidate {
		c := byArtifact[artifactID]
		if c == nil {
			c = &mavenCandidate{pathsByVersion: map[string][]string{}, hashed: map[string]bool{}}
			byArtifact[artifactID] = c
		}
		return c
	}
	stored, err := maven.ListFiles(ctx, p.d.DB, repository)
	if err != nil {
		return err
	}
	for _, f := range stored {
		artifactID, ours := platformArtifactOfPath(f.Parsed, f.GroupID, f.ArtifactID, f.Path)
		if !ours || !p.targets.namesMavenArtifact(artifactID) {
			continue
		}
		c := candidate(artifactID)
		if f.Parsed {
			c.pathsByVersion[f.Version] = append(c.pathsByVersion[f.Version], f.Path)
		} else {
			c.artifactLevel = append(c.artifactLevel, f.Path)
		}
	}
	hashes, err := maven.ContentHashKeys(ctx, p.d.DB, repository)
	if err != nil {
		return err
	}
	for _, key := range hashes {
		if artifactID, ours := platformArtifactOfName(key.Name); ours && p.targets.namesMavenArtifact(artifactID) {
			candidate(artifactID).hashed[key.Version] = true
		}
	}
	for _, artifactID := range sortedKeys(byArtifact) {
		c := byArtifact[artifactID]
		name := mavenGroup + ":" + artifactID
		origins, err := releaseorigin.Publishers(ctx, p.d.DB, mavenOrigin, name)
		if err != nil {
			return err
		}
		versions := map[string]bool{}
		for version := range c.pathsByVersion {
			versions[version] = true
		}
		for version := range c.hashed {
			versions[version] = true
		}
		going := map[string]bool{}
		for _, version := range sortedKeys(versions) {
			publisher, recorded := origins[version]
			if p.goes(mavenOrigin, name, version, publisher, recorded) {
				going[version] = true
			}
		}
		if len(going) == 0 {
			continue
		}
		var gone []string
		fail := func(what string, err error) error {
			p.add("maven", repository, name, gone)
			return fmt.Errorf("%s %s: %w", name, what, err)
		}
		// One version at a time: its files and its content hash go
		// together, so half a version is never left.
		for _, version := range sortedKeys(going) {
			if len(c.pathsByVersion[version]) > 0 {
				_, err = maven.DeleteVersion(ctx, p.d, repository, mavenGroup, artifactID, version)
			} else {
				_, err = maven.DeleteContentHash(ctx, p.d.DB, repository, name, version)
			}
			if err != nil {
				return fail(version, err)
			}
			gone = append(gone, version)
		}
		// maven-metadata.xml lists the artifact's versions: it stays while
		// one of them does.
		everyVersionGoes := true
		for version := range c.pathsByVersion {
			everyVersionGoes = everyVersionGoes && going[version]
		}
		if everyVersionGoes && len(c.artifactLevel) > 0 {
			if err := maven.DeleteFiles(ctx, p.d, repository, c.artifactLevel, nil); err != nil {
				return fail("artifact-level files", err)
			}
		}
		p.add("maven", repository, name, gone)
	}
	return nil
}

// --- npm ---

// npm removes the versions a named repository published, of the candidate
// packages. The dist-tags that name a going version go first: npm.Delete
// refuses a version a tag names. Every other dist-tag stays. npm.Delete
// leaves the tombstone, which is right: a decommissioned coordinate must
// never come to mean other bytes.
func (p *run) npm(ctx context.Context, repository string) error {
	for _, name := range p.targets.npmPackages() {
		rows, err := npm.Versions(ctx, p.d.DB, repository, name)
		if err != nil {
			return err
		}
		published := map[string]bool{}
		versions := map[string]bool{}
		for _, v := range rows {
			published[v.Version], versions[v.Version] = true, true
		}
		hashes, err := contenthash.List(ctx, p.d.DB, repository, contenthash.NPM, name)
		if err != nil {
			return err
		}
		for _, h := range hashes {
			versions[h.Version] = true
		}
		if len(versions) == 0 {
			continue
		}
		origins, err := releaseorigin.Publishers(ctx, p.d.DB, npmOrigin, name)
		if err != nil {
			return err
		}
		going := map[string]bool{}
		for _, version := range sortedKeys(versions) {
			publisher, recorded := origins[version]
			if p.goes(npmOrigin, name, version, publisher, recorded) {
				going[version] = true
			}
		}
		if len(going) == 0 {
			continue
		}
		tags, err := npm.DistTags(ctx, p.d.DB, repository, name)
		if err != nil {
			return err
		}
		for _, tag := range tags {
			if going[tag.Version] {
				if _, err := npm.DeleteDistTag(ctx, p.d, repository, name, tag.Tag); err != nil {
					return fmt.Errorf("%s dist-tag %s: %w", name, tag.Tag, err)
				}
			}
		}
		var gone []string
		for _, version := range sortedKeys(going) {
			if published[version] {
				err = npm.Delete(ctx, p.d, repository, name, version)
			}
			if err == nil {
				// The hash of a version whose row is gone already.
				// npm.Delete took the hash of a version with a row.
				_, err = contenthash.Delete(ctx, p.d.DB, repository, contenthash.NPM, name, version)
			}
			if err != nil {
				p.add("npm", repository, name, gone)
				return fmt.Errorf("%s %s: %w", name, version, err)
			}
			gone = append(gone, version)
		}
		p.add("npm", repository, name, gone)
	}
	return nil
}

// --- oci ---

// image removes the image <A> of one images repository, judged per tag.
// When the image has a tag and every tag goes, every manifest of the image
// goes, tagged or not. When a tag survives, only the manifests go that a
// going tag names and no surviving tag names. An image with no tag has no
// recorded publisher and keeps its manifests.
//
// One oci.Collect does it: tags first, then manifests, then the sweep of
// the blobs no manifest names any more. Collect keeps what would break an
// image and what is younger than the grace period; only what it says went
// is reported.
func (p *run) image(ctx context.Context, repository string) error {
	registry, err := oci.For(p.d)
	if err != nil {
		return err
	}
	image := p.targets.application
	name := repository + "/" + image
	tags, err := registry.Tags(ctx, repository, image)
	if err != nil {
		return err
	}
	manifests, err := registry.Manifests(ctx, repository, image)
	if err != nil {
		return err
	}
	if len(tags) == 0 && len(manifests) == 0 {
		return nil
	}
	origins, err := releaseorigin.Publishers(ctx, p.d.DB, dockerOrigin, name)
	if err != nil {
		return err
	}
	var c oci.Collection
	namedByGoing, surviving := map[string]bool{}, map[string]bool{}
	for _, tag := range tags {
		publisher, recorded := origins[tag.Tag]
		if p.goes(dockerOrigin, name, tag.Tag, publisher, recorded) {
			c.Tags = append(c.Tags, oci.TagRef{Repository: repository, Image: image, Tag: tag.Tag})
			namedByGoing[tag.Digest] = true
		} else {
			surviving[tag.Digest] = true
		}
	}
	everyTagGoes := len(c.Tags) > 0 && len(c.Tags) == len(tags)
	for _, m := range manifests {
		if everyTagGoes || (namedByGoing[m.Digest] && !surviving[m.Digest]) {
			c.Manifests = append(c.Manifests, oci.ManifestRef{Repository: repository, Image: image, Digest: m.Digest})
		}
	}
	if len(c.Tags) == 0 && len(c.Manifests) == 0 {
		return nil
	}
	// The grace period is the GC's: Collect also sweeps blobs that no
	// manifest names, and with no grace it would take the layers of a push
	// in flight.
	c.Grace = p.grace
	got, err := registry.Collect(ctx, c)
	var versions []string
	for _, tag := range got.Tags {
		versions = append(versions, tag.Tag)
	}
	for _, m := range got.Manifests {
		versions = append(versions, m.Digest)
	}
	p.add("oci", repository, image, versions)
	for _, kept := range got.Kept {
		what := ""
		switch {
		case kept.Tag != nil:
			what = "the tag " + kept.Tag.Tag
		case kept.Manifest != nil:
			what = "the manifest " + kept.Manifest.Digest
		}
		p.d.Log.Info(fmt.Sprintf("application purge of %s keeps %s of %s: %s", p.targets.application, what, name, kept.Reason))
	}
	for _, b := range got.Broken {
		p.d.Log.Warn("application purge: the sweep found a manifest it cannot read", "image", b.Name, "digest", b.Digest,
			"problem", b.Problem, "removed", b.Removed, "keptBecause", b.KeptBecause)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

// --- sbom ---

// sboms removes the documents that describe a candidate package, each
// judged by the publisher of the coordinate it describes (the document's
// own type and name are release_origin's spelling). The match is by the
// naming rules, not by what this call removed: the document of an artifact
// that is gone already still goes.
func (p *run) sboms(ctx context.Context, repository string, imageRepositories []string) error {
	if repository != sbom.Repository {
		// sbom.Delete knows the seeded repository only. Keep the rest.
		p.d.Log.Warn(fmt.Sprintf("application purge of %s keeps the sbom repository %s whole: only %s can be purged",
			p.targets.application, repository, sbom.Repository))
		return nil
	}
	entries, err := sbom.List(ctx, p.d.DB, repository)
	if err != nil {
		return err
	}
	type described struct{ packageType, packageName string }
	going := map[string]map[string]bool{} // "<type>/<name>" -> versions
	of := map[string]described{}
	origins := map[string]map[string]releaseorigin.Publisher{}
	for _, e := range entries {
		if !p.targets.namesSbom(e.PackageType, e.PackageName, imageRepositories) {
			continue
		}
		key := e.PackageType + "/" + e.PackageName
		if _, read := origins[key]; !read {
			if origins[key], err = releaseorigin.Publishers(ctx, p.d.DB, e.PackageType, e.PackageName); err != nil {
				return err
			}
		}
		publisher, recorded := origins[key][e.Version]
		if p.goes(e.PackageType, e.PackageName, e.Version, publisher, recorded) {
			if going[key] == nil {
				going[key] = map[string]bool{}
			}
			going[key][e.Version] = true
			of[key] = described{e.PackageType, e.PackageName}
		}
	}
	for _, key := range sortedKeys(going) {
		var gone []string
		for _, version := range sortedKeys(going[key]) {
			was, err := sbom.Delete(ctx, p.d, of[key].packageType, of[key].packageName, version)
			if err != nil {
				p.add("sbom", repository, key, gone)
				return fmt.Errorf("%s %s: %w", key, version, err)
			}
			if was {
				gone = append(gone, version)
			}
		}
		p.add("sbom", repository, key, gone)
	}
	return nil
}
