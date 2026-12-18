package npm

import (
	"regexp"
	"strings"
	"unicode"
)

// The path grammar of the Java service (NpmPaths). The routes match the
// escaped path as the client sent it: %2f stays %2f.
const (
	reRepository = `([a-z0-9][a-z0-9._-]{0,63})`
	reComponent  = `[A-Za-z0-9][A-Za-z0-9._~-]{0,213}`
	rePackage    = `((?:@` + reComponent + `(?:/|%2[fF]))?` + reComponent + `)`
	reFile       = `([A-Za-z0-9][A-Za-z0-9._~+-]{0,255}\.tgz)`
	reTag        = `([A-Za-z0-9][A-Za-z0-9._~-]{0,63})`
)

var (
	mountPrefix    = `(?:` + Mount + `|` + MirrorMount + `)`
	routePackument = regexp.MustCompile(`^` + mountPrefix + `/` + reRepository + `/` + rePackage + `$`)
	routeTarball   = regexp.MustCompile(`^` + mountPrefix + `/` + reRepository + `/` + rePackage + `/-/` + reFile + `$`)
	routeDistTags  = regexp.MustCompile(`^` + mountPrefix + `/` + reRepository + `/-/package/` + rePackage + `/dist-tags$`)
	routeDistTag   = regexp.MustCompile(`^` + mountPrefix + `/` + reRepository + `/-/package/` + rePackage + `/dist-tags/` + reTag + `$`)
	routePing      = regexp.MustCompile(`^` + mountPrefix + `/` + reRepository + `/-/ping$`)

	nameComponent = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._~-]*$`)
)

// packageName is an npm package name: "name" or "@scope/name".
type packageName struct {
	full     string // with the scope, the slash not encoded
	unscoped string // the part after the scope
}

// parsePackage reads a name from a path segment. Only %2f and %2F are
// decoded, as in the Java service. A bad name is a 400.
func parsePackage(raw string) (packageName, error) {
	decoded := strings.NewReplacer("%2f", "/", "%2F", "/").Replace(raw)
	bad := refuse(400, "not a valid npm package name: "+decoded)
	if decoded == "" || len(decoded) > 214 {
		return packageName{}, bad
	}
	if !strings.HasPrefix(decoded, "@") {
		if !nameComponent.MatchString(decoded) {
			return packageName{}, bad
		}
		return packageName{full: decoded, unscoped: decoded}, nil
	}
	slash := strings.IndexByte(decoded, '/')
	if slash < 2 || slash == len(decoded)-1 {
		return packageName{}, refuse(400, "a scoped package must be written @scope/name, not: "+decoded)
	}
	scope, unscoped := decoded[1:slash], decoded[slash+1:]
	if !nameComponent.MatchString(scope) || !nameComponent.MatchString(unscoped) {
		return packageName{}, bad
	}
	return packageName{full: decoded, unscoped: unscoped}, nil
}

// tarballFile is the file name a version's tarball is served under: the
// unscoped name, a dash, the version.
func (p packageName) tarballFile(version string) string {
	return p.unscoped + "-" + version + ".tgz"
}

// versionOfTarball takes the version out of a tarball file name. The name
// part is compared without case, the version is kept as written. ok is false
// when the file is not a tarball of this package.
func (p packageName) versionOfTarball(file string) (version string, ok bool) {
	stem, isTgz := strings.CutSuffix(file, ".tgz")
	prefix := p.unscoped + "-"
	if !isTgz || len(stem) <= len(prefix) || !strings.EqualFold(stem[:len(prefix)], prefix) {
		return "", false
	}
	return stem[len(prefix):], true
}

// escaped is the name as one path segment: the slash of a scope as %2f.
func (p packageName) escaped() string { return strings.Replace(p.full, "/", "%2f", 1) }

// segments are the directory levels of the package on the volume.
func (p packageName) segments() []string { return strings.Split(p.full, "/") }

// blank is Java's String.isBlank: empty, or only white space by
// Character.isWhitespace (which leaves out the no-break spaces).
func blank(s string) bool {
	for _, r := range s {
		switch {
		case r == 0x00a0 || r == 0x2007 || r == 0x202f || r == 0x0085:
			return false
		case r >= 0x1c && r <= 0x1f:
		case !unicode.IsSpace(r):
			return false
		}
	}
	return true
}
