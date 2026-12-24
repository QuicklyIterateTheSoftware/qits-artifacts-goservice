package purge

import (
	"sort"
	"strings"
)

// Step 1 of the match: which names make a package a candidate. A port of
// the Targets record of the Java ApplicationPurge. Every rule is an
// equality on a naming convention, never a prefix match: qits-system is a
// prefix of other repositories' names.

const (
	// mavenGroup is the platform's own Maven group. Nothing outside it is
	// an application's to purge.
	mavenGroup     = "eu.wohlben.qits"
	mavenGroupPath = "eu/wohlben/qits"
	npmScope       = "@qits/"
	pacts          = "-pacts-"
	goldenMasters  = "-golden-masters"
)

// The release_origin package types, in lower case as the listener stores them.
const (
	docsOrigin   = "docs"
	mavenOrigin  = "maven"
	npmOrigin    = "npm"
	dockerOrigin = "docker"
)

// targets is the application (A), its project and the repositories named with
// it (R). The project makes no candidate: it decides with the publisher
// (run.goes).
type targets struct {
	application  string
	project      string
	repositories map[string]bool
	// sorted is repositories in byte order, for the rules that walk them.
	sorted []string
}

func newTargets(application, project string, repositories map[string]bool) targets {
	t := targets{application: application, project: project, repositories: repositories}
	for name := range repositories {
		t.sorted = append(t.sorted, name)
	}
	sort.Strings(t.sorted)
	return t
}

// namesSite: @<scope>/<A> or @<scope>/<R>. The part after the first slash
// must be equal, and the scope must have at least one character.
func (t targets) namesSite(site string) bool {
	slash := strings.IndexByte(site, '/')
	if !strings.HasPrefix(site, "@") || slash < 2 {
		return false
	}
	name := site[slash+1:]
	return name == t.application || t.repositories[name]
}

// namesMavenArtifact: <A>, <A>-golden-masters, <R>, <R>-pacts-<provider>
// or <consumer>-pacts-<R>, with a non-empty provider or consumer.
func (t targets) namesMavenArtifact(artifactID string) bool {
	if artifactID == t.application || artifactID == t.application+goldenMasters || t.repositories[artifactID] {
		return true
	}
	for _, repository := range t.sorted {
		asConsumer, asProvider := repository+pacts, pacts+repository
		if (strings.HasPrefix(artifactID, asConsumer) && len(artifactID) > len(asConsumer)) ||
			(strings.HasSuffix(artifactID, asProvider) && len(artifactID) > len(asProvider)) {
			return true
		}
	}
	return false
}

// npmPackages: @qits/<A'>-golden-masters, @qits/<A>, @qits/<A'> and
// @qits/<R>, where A' is A without one leading "qits-". In the Java
// service's order, each name once.
func (t targets) npmPackages() []string {
	bare := strings.TrimPrefix(t.application, "qits-")
	var names []string
	seen := map[string]bool{}
	add := func(name string) {
		if !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}
	add(npmScope + bare + goldenMasters)
	add(npmScope + t.application)
	add(npmScope + bare)
	for _, repository := range t.sorted {
		add(npmScope + repository)
	}
	return names
}

// namesSbom: the document describes a package the rules above name. Every
// other package type (go too) never matches.
func (t targets) namesSbom(packageType, packageName string, imageRepositories []string) bool {
	switch packageType {
	case "maven":
		artifactID, ok := platformArtifactOfName(packageName)
		return ok && t.namesMavenArtifact(artifactID)
	case "npm":
		for _, name := range t.npmPackages() {
			if name == packageName {
				return true
			}
		}
		return false
	case "docker":
		for _, images := range imageRepositories {
			if packageName == images+"/"+t.application {
				return true
			}
		}
		return false
	case "daemon":
		return packageName == t.application || t.repositories[packageName]
	}
	return false
}

// platformArtifactOfName is the artifactId of groupId:artifactId when the
// group is the platform's own.
func platformArtifactOfName(packageName string) (string, bool) {
	return strings.CutPrefix(packageName, mavenGroup+":")
}

// platformArtifactOfPath is the artifactId of a stored Maven file in the
// platform's own group. A path that parses decides by its parsed group, so
// eu/wohlben/qits/x/foo/1/foo-1.jar is eu.wohlben.qits.x:foo and never the
// artifact x. A path that does not parse (an artifact-level file) is named
// by the segment after the group, when it has at least five segments.
func platformArtifactOfPath(parsed bool, groupID, artifactID, path string) (string, bool) {
	if parsed {
		return artifactID, groupID == mavenGroup
	}
	segments := strings.Split(path, "/")
	// Java's String.split drops trailing empty parts.
	for len(segments) > 0 && segments[len(segments)-1] == "" {
		segments = segments[:len(segments)-1]
	}
	if strings.HasPrefix(path, mavenGroupPath+"/") && len(segments) >= 5 {
		return segments[3], true
	}
	return "", false
}
