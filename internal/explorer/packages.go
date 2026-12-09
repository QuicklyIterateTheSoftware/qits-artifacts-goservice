package explorer

import (
	"net/http"
	"sort"
	"strings"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/maven"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/npm"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
)

// --- npm ---

// packageJSON is the Java PackageSummary. Latest is the version the latest
// dist-tag names, or null.
type packageJSON struct {
	Name         string  `json:"name"`
	VersionCount int64   `json:"versionCount"`
	Latest       *string `json:"latest"`
}

// packageVersionJSON is the Java PackageVersionSummary.
type packageVersionJSON struct {
	Version          string   `json:"version"`
	TarballSizeBytes *int64   `json:"tarballSizeBytes"`
	PublishedAt      instant  `json:"publishedAt"`
	AccessedAt       *instant `json:"accessedAt"`
	DistTags         []string `json:"distTags"`
}

func packageVersionOf(v npm.Version) packageVersionJSON {
	size := v.SizeBytes
	return packageVersionJSON{Version: v.Version, TarballSizeBytes: &size, PublishedAt: at(v.PublishedAt), AccessedAt: optional(v.AccessedAt), DistTags: []string{}}
}

// tagVersions puts on each version the dist-tags that name it, ascending.
// tags is tag -> version.
func tagVersions(list []packageVersionJSON, tags map[string]string) {
	named := map[string][]string{}
	for tag, version := range tags {
		named[version] = append(named[version], tag)
	}
	for i := range list {
		list[i].DistTags = named[list[i].Version]
		if list[i].DistTags == nil {
			list[i].DistTags = []string{}
		}
		sort.Strings(list[i].DistTags)
	}
}

// npmPackages is listNpmPackages: the packages of an npm repository, by name.
func (h *handlers) npmPackages(w http.ResponseWriter, r *http.Request) {
	repo, ok := h.repository(w, r, repositories.NPMPackages)
	if !ok {
		return
	}
	rows, err := npm.Packages(r.Context(), h.d.DB, repo)
	list := make([]packageJSON, 0, len(rows))
	for _, p := range rows {
		list = append(list, packageJSON{Name: p.Name, VersionCount: p.VersionCount, Latest: p.Latest})
	}
	if err == nil && h.d.Upstream.Enabled() { // upstream
		list, err = h.unionNpmPackages(w, r, repo, list)
	}
	h.finish(w, "listing the packages of "+repo, map[string]any{"packages": list}, err)
}

// npmVersions is listNpmVersionSummaries: the versions of one package, by
// version text (not semver).
func (h *handlers) npmVersions(w http.ResponseWriter, r *http.Request, pkg string) {
	repo, ok := h.repository(w, r, repositories.NPMPackages)
	if !ok {
		return
	}
	list, err := h.listNpmVersions(w, r, repo, pkg)
	h.finish(w, "listing the versions of "+pkg, map[string]any{"versions": list}, err)
}

func (h *handlers) listNpmVersions(w http.ResponseWriter, r *http.Request, repo, pkg string) ([]packageVersionJSON, error) {
	ctx := r.Context()
	rows, err := npm.Versions(ctx, h.d.DB, repo, pkg)
	if err != nil {
		return nil, err
	}
	distTags, err := npm.DistTags(ctx, h.d.DB, repo, pkg)
	if err != nil {
		return nil, err
	}
	tags := map[string]string{}
	for _, t := range distTags {
		tags[t.Tag] = t.Version
	}
	if h.d.Upstream.Enabled() { // upstream
		return h.unionNpmVersions(w, r, rows, tags)
	}
	list := make([]packageVersionJSON, 0, len(rows))
	for _, v := range rows {
		list = append(list, packageVersionOf(v))
	}
	tagVersions(list, tags)
	return list, nil
}

// --- Maven ---

// mavenPackageJSON is the Java MavenPackageSummary. Name is
// groupId:artifactId. SizeBytes is the plain sum of the files.
type mavenPackageJSON struct {
	Name         string `json:"name"`
	VersionCount int64  `json:"versionCount"`
	SizeBytes    int64  `json:"sizeBytes"`
}

// mavenVersionJSON is the Java MavenVersionSummary. PublishedAt is the
// earliest file of the version.
type mavenVersionJSON struct {
	Version     string   `json:"version"`
	Files       []string `json:"files"`
	SizeBytes   int64    `json:"sizeBytes"`
	PublishedAt instant  `json:"publishedAt"`
}

// foldMavenPackages makes one line per groupId:artifactId of the files that
// keep accepts, by name.
func foldMavenPackages(files []maven.File, keep func(maven.File) bool) []mavenPackageJSON {
	type sums struct {
		versions map[string]bool
		size     int64
	}
	byName := map[string]*sums{}
	for _, f := range files {
		if !f.Parsed || !keep(f) {
			continue
		}
		name := f.GroupID + ":" + f.ArtifactID
		s := byName[name]
		if s == nil {
			s = &sums{versions: map[string]bool{}}
			byName[name] = s
		}
		s.versions[f.Version] = true
		s.size += f.SizeBytes
	}
	out := make([]mavenPackageJSON, 0, len(byName))
	for name, s := range byName {
		out = append(out, mavenPackageJSON{Name: name, VersionCount: int64(len(s.versions)), SizeBytes: s.size})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// foldMavenVersions makes one line per version of the files of one
// coordinate, by version text. The files keep their order (by path).
func foldMavenVersions(files []maven.File) []mavenVersionJSON {
	byVersion := map[string]*mavenVersionJSON{}
	for _, f := range files {
		if !f.Parsed {
			continue
		}
		v := byVersion[f.Version]
		if v == nil {
			v = &mavenVersionJSON{Version: f.Version, PublishedAt: at(f.StoredAt)}
			byVersion[f.Version] = v
		}
		v.Files = append(v.Files, f.Name)
		v.SizeBytes += f.SizeBytes
		if f.StoredAt.Before(v.PublishedAt.Time) {
			v.PublishedAt = at(f.StoredAt)
		}
	}
	out := make([]mavenVersionJSON, 0, len(byVersion))
	for _, v := range byVersion {
		out = append(out, *v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Version < out[j].Version })
	return out
}

func every(maven.File) bool { return true }

// mavenPackages is listMavenPackages: the coordinates of a Maven repository.
func (h *handlers) mavenPackages(w http.ResponseWriter, r *http.Request) {
	repo, ok := h.repository(w, r, repositories.MavenPackages)
	if !ok {
		return
	}
	files, err := maven.ListFiles(r.Context(), h.d.DB, repo)
	list := foldMavenPackages(files, every)
	if err == nil && h.d.Upstream.Enabled() { // upstream
		list, err = h.unionMavenPackages(w, r, files, list)
	}
	h.finish(w, "listing the Maven packages of "+repo, map[string]any{"packages": list}, err)
}

// mavenVersions is listMavenVersionSummaries: the versions of one
// groupId:artifactId.
func (h *handlers) mavenVersions(w http.ResponseWriter, r *http.Request, coordinate string) {
	repo, ok := h.repository(w, r, repositories.MavenPackages)
	if !ok {
		return
	}
	var files []maven.File
	var err error
	// Anything that is not exactly groupId:artifactId names no file.
	if group, artifact, found := strings.Cut(coordinate, ":"); found {
		files, err = maven.ListArtifactFiles(r.Context(), h.d.DB, repo, group, artifact)
	}
	list := foldMavenVersions(files)
	if err == nil && h.d.Upstream.Enabled() { // upstream
		list, err = h.unionMavenVersions(w, r, files, list)
	}
	h.finish(w, "listing the versions of "+coordinate, map[string]any{"versions": list}, err)
}
