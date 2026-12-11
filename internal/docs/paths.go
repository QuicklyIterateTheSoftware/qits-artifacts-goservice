package docs

import (
	"net/url"
	"regexp"
	"strings"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
)

// The path grammar of the Java service (DocsPaths). A site name has one to
// four segments; "@" and the slashes between segments may be percent-encoded.
// The "/-/" before the version is literal only. A segment starts with "@" or
// a letter or digit, so "-" and ".." are never a segment.
const (
	reRepository = `[a-z0-9][a-z0-9._-]{0,63}`
	reAt         = `(?:@|%40)`
	reSlash      = `(?:/|%2[fF])`
	reSegment    = `(?:` + reAt + `?[A-Za-z0-9][A-Za-z0-9._~-]{0,127})`
	reName       = reSegment + `(?:` + reSlash + reSegment + `){0,3}`
	reVersion    = `[A-Za-z0-9][A-Za-z0-9._+-]{0,127}`
)

var (
	sitesRE  = regexp.MustCompile(`^` + Mount + `/(` + reRepository + `)$`)
	siteRE   = regexp.MustCompile(`^` + Mount + `/(` + reRepository + `)/(` + reName + `)$`)
	bundleRE = regexp.MustCompile(`^` + Mount + `/(` + reRepository + `)/(` + reName + `)/-/(` + reVersion + `)$`)
	fileRE   = regexp.MustCompile(`^` + Mount + `/(` + reRepository + `)/(` + reName + `)/-/(` + reVersion + `)/(.+)$`)
)

// match applies re to the escaped request path and returns the groups,
// percent-decoded. ok is false when the path is not that route.
func match(re *regexp.Regexp, escapedPath string) (groups []string, ok bool) {
	m := re.FindStringSubmatch(escapedPath)
	if m == nil {
		return nil, false
	}
	groups = make([]string, len(m)-1)
	for i, g := range m[1:] {
		decoded, err := url.PathUnescape(g)
		if err != nil {
			return nil, false
		}
		groups[i] = decoded
	}
	return groups, true
}

// Dir is the directory of one version on the volume:
// docs/<repository>/<name segments>/-/<version>. A name segment is never
// "-", so the "-" marks where the name ends, as in the URL.
func Dir(repository, name, version string) (string, error) {
	segments := append(strings.Split(name, "/"), "-", version)
	return repositories.Path(repositories.Docs, repository, segments...)
}
