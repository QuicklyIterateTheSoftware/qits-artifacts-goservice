package gomod

import (
	"math/big"
	"regexp"
	"strings"
)

// Version is a canonical Go version: vMAJOR.MINOR.PATCH, an optional
// pre-release and an optional "+incompatible". The platform's own form
// v0.YYYYMMDD.HMMSS is one of them; nothing here knows it.
type Version struct {
	Text                string
	major, minor, patch *big.Int
	// Prerelease is the part after "-", or "" when there is none.
	Prerelease   string
	Incompatible bool
}

const (
	number = `(0|[1-9][0-9]*)`
	ident  = `(?:0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)`
)

var (
	canonicalRE = regexp.MustCompile(`^v` + number + `\.` + number + `\.` + number +
		`(?:-(` + ident + `(?:\.` + ident + `)*))?(\+incompatible)?$`)
	// Go's own pseudoVersionRE.
	pseudoRE = regexp.MustCompile(`^v[0-9]+\.(0\.0-|\d+\.\d+-([^+]*\.)?0\.)\d{14}-[A-Za-z0-9]+(\+[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$`)
)

// ParseVersion reads a canonical version. ok is false for anything else:
// "1.0.0", "v1.0", "master", a leading zero, build metadata other than
// "+incompatible", more than 128 characters.
func ParseVersion(text string) (v Version, ok bool) {
	if len([]rune(text)) > 128 {
		return Version{}, false
	}
	m := canonicalRE.FindStringSubmatch(text)
	if m == nil {
		return Version{}, false
	}
	n := func(s string) *big.Int { i, _ := new(big.Int).SetString(s, 10); return i }
	return Version{Text: text, major: n(m[1]), minor: n(m[2]), patch: n(m[3]), Prerelease: m[4], Incompatible: m[5] != ""}, true
}

// IsPseudo says whether the version is a pseudo-version (a commit, not a tag).
func (v Version) IsPseudo() bool { return pseudoRE.MatchString(v.Text) }

// IsPrerelease says whether the version has a pre-release part.
func (v Version) IsPrerelease() bool { return v.Prerelease != "" }

// Released says whether the version is a release: no pre-release, no pseudo-version.
func (v Version) Released() bool { return !v.IsPrerelease() && !v.IsPseudo() }

// Compare orders two versions by semver precedence. "+incompatible" plays no part.
func (v Version) Compare(o Version) int {
	if c := v.major.Cmp(o.major); c != 0 {
		return c
	}
	if c := v.minor.Cmp(o.minor); c != 0 {
		return c
	}
	if c := v.patch.Cmp(o.patch); c != 0 {
		return c
	}
	return comparePrerelease(v.Prerelease, o.Prerelease)
}

// comparePrerelease: no pre-release is above any pre-release.
func comparePrerelease(a, b string) int {
	switch {
	case a == "" && b == "":
		return 0
	case a == "":
		return 1
	case b == "":
		return -1
	}
	left, right := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(left) && i < len(right); i++ {
		if c := compareIdentifier(left[i], right[i]); c != 0 {
			return c
		}
	}
	return len(left) - len(right)
}

func compareIdentifier(a, b string) int {
	numA, numB := isDigits(a), isDigits(b)
	switch {
	case numA && numB:
		x, _ := new(big.Int).SetString(a, 10)
		y, _ := new(big.Int).SetString(b, 10)
		return x.Cmp(y)
	case numA:
		return -1
	case numB:
		return 1
	}
	return strings.Compare(a, b)
}

func isDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// checkAgainst says why the version does not fit the module path's major
// suffix, or "" when it fits. Only a publish asks.
func (v Version) checkAgainst(module string) string {
	suffix := majorSuffix(module)
	one := big.NewInt(1)
	if suffix == 0 {
		if v.major.Cmp(one) > 0 && !v.Incompatible {
			return "version " + v.Text + " has major version " + v.major.String() + " but the module path has no /v" + v.major.String() + " suffix"
		}
		if v.major.Cmp(one) <= 0 && v.Incompatible {
			return "+incompatible is only for major version 2 or higher"
		}
		return ""
	}
	if v.Incompatible {
		return "+incompatible is not allowed on a module path with a /v" + itoa(suffix) + " suffix"
	}
	if v.major.Cmp(big.NewInt(int64(suffix))) != 0 {
		return "version " + v.Text + " does not match the module path's /v" + itoa(suffix) + " suffix"
	}
	return ""
}

// Latest picks what @latest names: the highest release, else the highest
// pre-release, else the highest pseudo-version. ok is false for no versions.
func Latest(versions []Version) (best Version, ok bool) {
	class := func(v Version) int {
		switch {
		case v.IsPseudo():
			return 0
		case v.IsPrerelease():
			return 1
		}
		return 2
	}
	for _, v := range versions {
		if !ok || class(v) > class(best) || class(v) == class(best) && v.Compare(best) > 0 {
			best, ok = v, true
		}
	}
	return best, ok
}

// better says whether @latest prefers a over b.
func better(a, b Version) bool {
	best, _ := Latest([]Version{b, a})
	return best.Text == a.Text && a.Text != b.Text
}
