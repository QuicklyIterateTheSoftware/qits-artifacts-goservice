package npm

import (
	"regexp"
	"strings"
)

// Semver is a version by the Java service's strict grammar (NpmSemver): no
// "v", no ranges, no leading zeros. Numbers are kept as digits, so there is
// no size limit (2026.801.63140 is fine).
type Semver struct {
	major, minor, patch string
	prerelease          []string
}

var (
	semverPattern = regexp.MustCompile(`^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)` +
		`(?:-((?:0|[1-9]\d*|\d*[A-Za-z-][0-9A-Za-z-]*)(?:\.(?:0|[1-9]\d*|\d*[A-Za-z-][0-9A-Za-z-]*))*))?` +
		`(?:\+([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?$`)
	numericPattern = regexp.MustCompile(`^\d+$`)
)

// ParseSemver parses version. ok is false when it is not a semver version.
func ParseSemver(version string) (Semver, bool) {
	m := semverPattern.FindStringSubmatch(version)
	if m == nil {
		return Semver{}, false
	}
	v := Semver{major: m[1], minor: m[2], patch: m[3]}
	if m[4] != "" {
		v.prerelease = strings.Split(m[4], ".")
	}
	return v, true
}

// IsPrerelease reports whether the version has a prerelease part.
func (v Semver) IsPrerelease() bool { return len(v.prerelease) > 0 }

// Compare orders by semver precedence (semver.org, 11): negative when v is
// lower than other, zero when equal, positive when higher. Build metadata
// does not count.
func (v Semver) Compare(other Semver) int {
	for _, pair := range [][2]string{{v.major, other.major}, {v.minor, other.minor}, {v.patch, other.patch}} {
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
	return strings.Compare(a, b)
}

func compareNumeric(a, b string) int {
	if len(a) != len(b) {
		return len(a) - len(b)
	}
	return strings.Compare(a, b)
}

// CompareVersions orders two version strings as the content-hash "newest"
// read and the GC do: by semver precedence; a version that is not semver is
// lower than every semver version; two such versions compare as text.
func CompareVersions(a, b string) int {
	va, okA := ParseSemver(a)
	vb, okB := ParseSemver(b)
	switch {
	case okA && okB:
		return va.Compare(vb)
	case okA:
		return 1
	case okB:
		return -1
	}
	return strings.Compare(a, b)
}
