package npmgc

import (
	"regexp"
	"strings"
	"unicode/utf16"
)

// version is a strict semver version (the Java NpmSemver): no "v", no
// leading zeros, no coercion. The numbers stay digit strings, so a calver
// major or a long number never overflows.
//
// internal/npm has the same grammar and order (npm.ParseSemver), but it does
// not show the parts, and the range matcher needs them. The tests hold the
// two to the same answers.
type version struct {
	major, minor, patch string
	prerelease          []string
}

var (
	semverPattern = regexp.MustCompile(`^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)` +
		`(?:-((?:0|[1-9]\d*|\d*[A-Za-z-][0-9A-Za-z-]*)(?:\.(?:0|[1-9]\d*|\d*[A-Za-z-][0-9A-Za-z-]*))*))?` +
		`(?:\+([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?$`)
	numericPattern = regexp.MustCompile(`^\d+$`)
)

// parseVersion parses text. ok is false for anything that is not semver.
func parseVersion(text string) (version, bool) {
	m := semverPattern.FindStringSubmatch(text)
	if m == nil {
		return version{}, false
	}
	v := version{major: m[1], minor: m[2], patch: m[3]}
	if m[4] != "" {
		v.prerelease = strings.Split(m[4], ".")
	}
	return v, true
}

func (v version) isPrerelease() bool { return len(v.prerelease) > 0 }

// compare orders by semver precedence (semver.org, 11). Build metadata does
// not count.
func (v version) compare(other version) int {
	for _, pair := range [3][2]string{{v.major, other.major}, {v.minor, other.minor}, {v.patch, other.patch}} {
		if c := compareNumeric(pair[0], pair[1]); c != 0 {
			return c
		}
	}
	if len(v.prerelease) == 0 || len(other.prerelease) == 0 {
		// A release is higher than a prerelease of the same core.
		switch {
		case len(v.prerelease) == len(other.prerelease):
			return 0
		case len(v.prerelease) == 0:
			return 1
		}
		return -1
	}
	for i := 0; i < min(len(v.prerelease), len(other.prerelease)); i++ {
		if c := compareIdentifier(v.prerelease[i], other.prerelease[i]); c != 0 {
			return c
		}
	}
	return len(v.prerelease) - len(other.prerelease)
}

func compareIdentifier(a, b string) int {
	numA, numB := numericPattern.MatchString(a), numericPattern.MatchString(b)
	switch {
	case numA && numB:
		return compareNumeric(a, b)
	case numA:
		return -1 // a number is lower than a word
	case numB:
		return 1
	}
	return strings.Compare(a, b) // ASCII only, so bytes order as Java's chars
}

// compareNumeric compares two digit strings as numbers. They have no leading
// zeros, so the longer one is the larger.
func compareNumeric(a, b string) int {
	if len(a) != len(b) {
		return len(a) - len(b)
	}
	return strings.Compare(a, b)
}

// byPrecedence is Java's BY_PRECEDENCE: semver precedence, lowest first. A
// text that is not semver is below every version; two such texts compare as
// Java strings.
func byPrecedence(left, right string) int {
	l, okL := parseVersion(left)
	r, okR := parseVersion(right)
	switch {
	case okL && okR:
		return l.compare(r)
	case okL:
		return 1
	case okR:
		return -1
	}
	return javaCompare(left, right)
}

// javaCompare is String.compareTo: by UTF-16 code unit. It differs from byte
// order only for characters outside the basic plane.
func javaCompare(a, b string) int {
	if isASCII(a) && isASCII(b) {
		return strings.Compare(a, b)
	}
	x, y := utf16.Encode([]rune(a)), utf16.Encode([]rune(b))
	for i := 0; i < min(len(x), len(y)); i++ {
		if x[i] != y[i] {
			return int(x[i]) - int(y[i])
		}
	}
	return len(x) - len(y)
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}
