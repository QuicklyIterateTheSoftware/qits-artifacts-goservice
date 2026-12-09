package npmgc

import (
	"math/big"
	"regexp"
	"strings"
)

// Range is a node-semver range, as far as the keep closure reads one. It is
// a port of the Java matcher (NpmKeepClosure.Range), function by function,
// and not a semver library: the two services must agree on every input, the
// odd ones too.
//
// A range is a list of comparator sets ("||" separates them). A version
// satisfies the range when it satisfies every comparator of one set.
type Range struct {
	sets [][]comparator
}

type comparator struct {
	operator string // "<", "<=", ">", ">=" or "="
	version  version
}

func (c comparator) test(candidate version) bool {
	order := candidate.compare(c.version)
	switch c.operator {
	case "<":
		return order < 0
	case "<=":
		return order <= 0
	case ">":
		return order > 0
	case ">=":
		return order >= 0
	}
	return order == 0
}

// Java's \s and \S. Go's \s has no vertical tab, so the class is written out.
const (
	space    = `[ \t\n\x0B\f\r]`
	notSpace = `[^ \t\n\x0B\f\r]`
)

var (
	// One comparator as written: an operator and a partial version.
	partPattern = regexp.MustCompile(`^(<=|>=|<|>|=|~>|~|\^)?v?(\d+|[xX*])(?:\.(\d+|[xX*]))?(?:\.(\d+|[xX*]))?` +
		`(?:-([0-9A-Za-z.-]+))?(?:\+[0-9A-Za-z.-]+)?$`)
	hyphenPattern   = regexp.MustCompile(`^(` + notSpace + `+)` + space + `+-` + space + `+(` + notSpace + `+)$`)
	spacedOperator  = regexp.MustCompile(`(<=|>=|<|>|=|~>|~|\^)` + space + `+`)
	spaces          = regexp.MustCompile(space + `+`)
	alternativeMark = "||"
)

// notARange is the Java IllegalArgumentException of the matcher. It is
// raised with panic inside this file and caught in ParseRange, so the code
// below reads like the Java code it must agree with.
type notARange string

func (e notARange) Error() string { return string(e) }

// ParseRange reads a range. The error is for anything the matcher cannot
// read: a dist-tag, a URL, a path, a number with a leading zero.
func ParseRange(spec string) (r Range, err error) {
	defer func() {
		if p := recover(); p != nil {
			bad, ok := p.(notARange)
			if !ok {
				panic(p)
			}
			r, err = Range{}, bad
		}
	}()
	var sets [][]comparator
	for _, alternative := range strings.Split(spec, alternativeMark) {
		// An operator may stand apart from its version (">= 1.2.3").
		text := spacedOperator.ReplaceAllString(javaTrim(alternative), "${1}")
		set := []comparator{}
		if hyphen := hyphenPattern.FindStringSubmatch(text); hyphen != nil {
			low := partialOf(hyphen[1])
			high := partialOf(hyphen[2])
			set = lowerBound(low, set)
			set = upperBoundInclusive(high, set)
		} else if text != "" {
			for _, token := range javaSplit(text) {
				set = desugar(token, set)
			}
		}
		sets = append(sets, set)
	}
	return Range{sets: sets}, nil
}

// javaSplit is String.split("\\s+"): trailing empty parts are dropped.
func javaSplit(text string) []string {
	parts := spaces.Split(text, -1)
	for len(parts) > 0 && parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	return parts
}

// javaTrim is String.trim: it cuts every character up to U+0020 from both ends.
func javaTrim(s string) string {
	start, end := 0, len(s)
	for start < end && s[start] <= ' ' {
		start++
	}
	for end > start && s[end-1] <= ' ' {
		end--
	}
	return s[start:end]
}

// Matches reports whether the version text is semver and satisfies the range.
func (r Range) Matches(text string) bool {
	candidate, ok := parseVersion(text)
	return ok && r.test(candidate)
}

// test reports whether candidate satisfies the range, with npm's rule for
// prereleases.
func (r Range) test(candidate version) bool {
	for _, set := range r.sets {
		if testSet(set, candidate) {
			return true
		}
	}
	return false
}

func testSet(set []comparator, candidate version) bool {
	for _, c := range set {
		if !c.test(candidate) {
			return false
		}
	}
	if !candidate.isPrerelease() {
		return true
	}
	// A prerelease is in the range only when the range names a prerelease
	// of the same major.minor.patch.
	for _, c := range set {
		bound := c.version
		if bound.isPrerelease() && bound.major == candidate.major && bound.minor == candidate.minor && bound.patch == candidate.patch {
			return true
		}
	}
	return false
}

// partial is one version as written. A part is nil when a wildcard or an
// omission leaves it open.
type partial struct {
	major, minor, patch, prerelease *string
}

// partialOf reads a version with no operator.
func partialOf(token string) partial {
	m := partPattern.FindStringSubmatch(token)
	if m == nil || m[1] != "" {
		panic(notARange("not a version: " + token))
	}
	var p partial
	p.major = wild(m[2])
	if p.major != nil {
		p.minor = wild(m[3])
	}
	if p.minor != nil {
		p.patch = wild(m[4])
	}
	if p.patch == nil && m[5] != "" {
		panic(notARange("a prerelease on a partial version: " + token))
	}
	if p.patch != nil && m[5] != "" {
		p.prerelease = &m[5]
	}
	return p
}

// wild is nil for a missing part and for "x", "X" and "*".
func wild(part string) *string {
	if part == "" || part == "x" || part == "X" || part == "*" {
		return nil
	}
	return &part
}

func or(part *string) string {
	if part == nil {
		return "0"
	}
	return *part
}

// floor is the lowest version the partial covers: open parts are 0.
func (p partial) floor() version {
	suffix := ""
	if p.prerelease != nil {
		suffix = "-" + *p.prerelease
	}
	return versionOf(or(p.major), or(p.minor), or(p.patch), suffix)
}

func desugar(token string, set []comparator) []comparator {
	m := partPattern.FindStringSubmatch(token)
	if m == nil {
		panic(notARange("not a comparator: " + token))
	}
	operator := m[1]
	p := partialOf(token[len(operator):])
	switch operator {
	case "^":
		return caret(p, set)
	case "~", "~>":
		return tilde(p, set)
	case "", "=":
		if p.patch != nil {
			return append(set, comparator{"=", p.floor()})
		}
		return upperBoundExclusiveOfPartial(p, lowerBound(p, set))
	case ">=":
		return lowerBound(p, set)
	case "<=":
		return upperBoundInclusive(p, set)
	case ">":
		switch {
		case p.major == nil:
			return append(set, comparator{"<", versionOf("0", "0", "0", "-0")}) // nothing
		case p.patch != nil:
			return append(set, comparator{">", p.floor()})
		}
		return append(set, comparator{">=", nextAfter(p)})
	case "<":
		switch {
		case p.major == nil:
			return append(set, comparator{"<", versionOf("0", "0", "0", "-0")}) // nothing
		case p.patch != nil:
			return append(set, comparator{"<", p.floor()})
		}
		return append(set, comparator{"<", withZeroPrerelease(p.floor())})
	}
	panic(notARange("unknown operator: " + operator))
}

// caret: the upper bound raises the leftmost part that is not zero.
func caret(p partial, set []comparator) []comparator {
	if p.major == nil {
		return set
	}
	set = append(set, comparator{">=", p.floor()})
	var upper version
	switch {
	case *p.major != "0" || p.minor == nil:
		upper = versionOf(inc(*p.major), "0", "0", "-0")
	case *p.minor != "0" || p.patch == nil:
		upper = versionOf("0", inc(*p.minor), "0", "-0")
	default:
		upper = versionOf("0", "0", inc(*p.patch), "-0")
	}
	return append(set, comparator{"<", upper})
}

func tilde(p partial, set []comparator) []comparator {
	if p.major == nil {
		return set
	}
	set = append(set, comparator{">=", p.floor()})
	var upper version
	if p.minor == nil {
		upper = versionOf(inc(*p.major), "0", "0", "-0")
	} else {
		upper = versionOf(*p.major, inc(*p.minor), "0", "-0")
	}
	return append(set, comparator{"<", upper})
}

func lowerBound(p partial, set []comparator) []comparator {
	if p.major != nil {
		set = append(set, comparator{">=", p.floor()})
	}
	return set
}

func upperBoundInclusive(p partial, set []comparator) []comparator {
	switch {
	case p.major == nil:
		return set
	case p.patch != nil:
		return append(set, comparator{"<=", p.floor()})
	}
	return upperBoundExclusiveOfPartial(p, set)
}

// upperBoundExclusiveOfPartial: "1" gives <2.0.0-0, "1.2" gives <1.3.0-0.
func upperBoundExclusiveOfPartial(p partial, set []comparator) []comparator {
	if p.major == nil {
		return set
	}
	return append(set, comparator{"<", withZeroPrerelease(nextAfter(p))})
}

// nextAfter is the first version above everything a partial covers: "1"
// gives 2.0.0, "1.2" gives 1.3.0.
func nextAfter(p partial) version {
	if p.minor == nil {
		return versionOf(inc(*p.major), "0", "0", "")
	}
	return versionOf(*p.major, inc(*p.minor), "0", "")
}

func withZeroPrerelease(v version) version {
	return versionOf(v.major, v.minor, v.patch, "-0")
}

func versionOf(major, minor, patch, suffix string) version {
	text := major + "." + minor + "." + patch + suffix
	v, ok := parseVersion(text)
	if !ok {
		panic(notARange("not a version: " + text))
	}
	return v
}

// inc adds one to a digit string as a big integer: a calver major does not
// have to fit a machine number.
func inc(digits string) string {
	n, ok := new(big.Int).SetString(digits, 10)
	if !ok {
		panic(notARange("not a number: " + digits))
	}
	return n.Add(n, big.NewInt(1)).String()
}
