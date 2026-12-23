package explorer

import (
	"context"
	"sort"
	"strings"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/apigen"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/maven"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/npm"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
)

// --- npm ---

// packageJSON is the Java PackageSummary. Latest is the version the latest
// dist-tag names, or null.
type packageJSON = apigen.PackageSummary

// packageVersionJSON is the Java PackageVersionSummary.
type packageVersionJSON = apigen.PackageVersionSummary

func packageVersionOf(v npm.Version) packageVersionJSON {
	return packageVersionJSON{Version: v.Version, TarballSizeBytes: v.SizeBytes, PublishedAt: at(v.PublishedAt), AccessedAt: optional(v.AccessedAt), DistTags: []string{}}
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

// ListNpmPackages is: the packages of an npm repository, by name.
func (h *handlers) ListNpmPackages(ctx context.Context, call apigen.ListNpmPackagesCall) (none apigen.ListNpmPackagesAnswer, _ error) {
	repo, refused, err := h.repository(ctx, call.Repo(), repositories.NPMPackages)
	switch {
	case err != nil:
		return none, err
	case refused != nil && refused.missing:
		return apigen.ListNpmPackages404(refused.why), nil
	case refused != nil:
		return apigen.ListNpmPackages400(refused.why), nil
	}
	rows, err := npm.Packages(ctx, h.d.DB, repo)
	list := make([]packageJSON, 0, len(rows))
	for _, p := range rows {
		list = append(list, packageJSON{Name: p.Name, VersionCount: p.VersionCount, Latest: p.Latest})
	}
	if err != nil {
		return none, &app.Failure{What: "listing the packages of " + repo, Err: err}
	}
	return apigen.ListNpmPackages200(apigen.ListNpmPackagesResponse{Packages: list}), nil
}

// ListNpmVersionSummaries is: the versions of one package, by
// version text (not semver).
func (h *handlers) ListNpmVersionSummaries(ctx context.Context, call apigen.ListNpmVersionSummariesCall) (none apigen.ListNpmVersionSummariesAnswer, _ error) {
	pkg := call.Package()
	repo, refused, err := h.repository(ctx, call.Repo(), repositories.NPMPackages)
	switch {
	case err != nil:
		return none, err
	case refused != nil && refused.missing:
		return apigen.ListNpmVersionSummaries404(refused.why), nil
	case refused != nil:
		return apigen.ListNpmVersionSummaries400(refused.why), nil
	}
	list, err := h.listNpmVersions(ctx, repo, pkg)
	if err != nil {
		return none, &app.Failure{What: "listing the versions of " + pkg, Err: err}
	}
	return apigen.ListNpmVersionSummaries200(apigen.ListNpmVersionsResponse{Versions: list}), nil
}

func (h *handlers) listNpmVersions(ctx context.Context, repo, pkg string) ([]packageVersionJSON, error) {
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
type mavenPackageJSON = apigen.MavenPackageSummary

// mavenVersionJSON is the Java MavenVersionSummary. PublishedAt is the
// earliest file of the version.
type mavenVersionJSON = apigen.MavenVersionSummary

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
	byVersion, first := map[string]*mavenVersionJSON{}, map[string]time.Time{}
	for _, f := range files {
		if !f.Parsed {
			continue
		}
		v := byVersion[f.Version]
		if v == nil {
			v = &mavenVersionJSON{Version: f.Version, Files: nil, SizeBytes: 0, PublishedAt: nil}
			byVersion[f.Version], first[f.Version] = v, f.StoredAt
		}
		v.Files = append(v.Files, f.Name)
		v.SizeBytes += f.SizeBytes
		if f.StoredAt.Before(first[f.Version]) {
			first[f.Version] = f.StoredAt
		}
	}
	out := make([]mavenVersionJSON, 0, len(byVersion))
	for _, v := range byVersion {
		v.PublishedAt = at(first[v.Version])
		out = append(out, *v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Version < out[j].Version })
	return out
}

func every(maven.File) bool { return true }

// ListMavenPackages is: the coordinates of a Maven repository.
func (h *handlers) ListMavenPackages(ctx context.Context, call apigen.ListMavenPackagesCall) (none apigen.ListMavenPackagesAnswer, _ error) {
	repo, refused, err := h.repository(ctx, call.Repo(), repositories.MavenPackages)
	switch {
	case err != nil:
		return none, err
	case refused != nil && refused.missing:
		return apigen.ListMavenPackages404(refused.why), nil
	case refused != nil:
		return apigen.ListMavenPackages400(refused.why), nil
	}
	files, err := maven.ListFiles(ctx, h.d.DB, repo)
	list := foldMavenPackages(files, every)
	if err != nil {
		return none, &app.Failure{What: "listing the Maven packages of " + repo, Err: err}
	}
	return apigen.ListMavenPackages200(apigen.ListMavenPackagesResponse{Packages: list}), nil
}

// ListMavenVersionSummaries is: the versions of one
// groupId:artifactId.
func (h *handlers) ListMavenVersionSummaries(ctx context.Context, call apigen.ListMavenVersionSummariesCall) (none apigen.ListMavenVersionSummariesAnswer, _ error) {
	coordinate := call.Coordinate()
	repo, refused, err := h.repository(ctx, call.Repo(), repositories.MavenPackages)
	switch {
	case err != nil:
		return none, err
	case refused != nil && refused.missing:
		return apigen.ListMavenVersionSummaries404(refused.why), nil
	case refused != nil:
		return apigen.ListMavenVersionSummaries400(refused.why), nil
	}
	var files []maven.File
	// Anything that is not exactly groupId:artifactId names no file.
	if group, artifact, found := strings.Cut(coordinate, ":"); found {
		files, err = maven.ListArtifactFiles(ctx, h.d.DB, repo, group, artifact)
	}
	list := foldMavenVersions(files)
	if err != nil {
		return none, &app.Failure{What: "listing the versions of " + coordinate, Err: err}
	}
	return apigen.ListMavenVersionSummaries200(apigen.ListMavenVersionsResponse{Versions: list}), nil
}
