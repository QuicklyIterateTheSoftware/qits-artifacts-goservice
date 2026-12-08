package maven

import (
	"strings"
	"unicode"
	"unicode/utf16"
)

// CompareVersions orders two Maven versions as the Java service does
// (MavenVersionOrder). It is a small subset of Maven's own order, kept as
// it is because <latest>, <release>, the content-hash "newest" and the GC's
// "newest two releases" all read it:
//
//  1. Split at the first "-": main part and qualifier.
//  2. A main part is numeric when it is dotted digits (1.0.10, 2026.801.85448).
//     A version whose main part is not numeric sorts after every numeric one;
//     two such versions compare as plain strings.
//  3. Numeric main parts compare number by number; a missing number is 0.
//  4. Then the qualifier rank: alpha/a, beta/b, milestone/m, rc/cr, snapshot,
//     none, sp, anything else. Then the qualifier text, case ignored.
//
// One difference from Java: a number too long for 64 bits is compared
// correctly here; the Java service answers 500 for it.
func CompareVersions(left, right string) int {
	if left == right {
		return 0
	}
	leftMain, leftQualifier := splitQualifier(left)
	rightMain, rightQualifier := splitQualifier(right)
	leftNumeric, rightNumeric := isNumericDotted(leftMain), isNumericDotted(rightMain)
	if !leftNumeric || !rightNumeric {
		if leftNumeric != rightNumeric {
			if leftNumeric {
				return -1
			}
			return 1
		}
		return compareUTF16(left, right, false)
	}
	if c := compareNumericDotted(leftMain, rightMain); c != 0 {
		return c
	}
	if l, r := qualifierRank(leftQualifier), qualifierRank(rightQualifier); l != r {
		if l < r {
			return -1
		}
		return 1
	}
	return compareUTF16(leftQualifier, rightQualifier, true)
}

func splitQualifier(version string) (main, qualifier string) {
	main, qualifier, _ = strings.Cut(version, "-")
	return main, qualifier
}

func qualifierRank(qualifier string) int {
	switch strings.ToLower(qualifier) {
	case "alpha", "a":
		return 1
	case "beta", "b":
		return 2
	case "milestone", "m":
		return 3
	case "rc", "cr":
		return 4
	case "snapshot":
		return 5
	case "":
		return 6
	case "sp":
		return 7
	}
	return 1 << 30
}

// isNumericDotted: not empty, and every token between dots is digits. As in
// Java, a trailing dot adds no token ("1." is numeric).
func isNumericDotted(main string) bool {
	if main == "" {
		return false
	}
	for _, token := range javaSplit(main, ".") {
		if token == "" {
			return false
		}
		for i := 0; i < len(token); i++ {
			if token[i] < '0' || token[i] > '9' {
				return false
			}
		}
	}
	return true
}

func compareNumericDotted(left, right string) int {
	l, r := javaSplit(left, "."), javaSplit(right, ".")
	for i := 0; i < max(len(l), len(r)); i++ {
		a, b := "0", "0"
		if i < len(l) {
			a = l[i]
		}
		if i < len(r) {
			b = r[i]
		}
		if c := compareDigits(a, b); c != 0 {
			return c
		}
	}
	return 0
}

// compareDigits compares two digit strings as numbers of any length.
func compareDigits(a, b string) int {
	a, b = strings.TrimLeft(a, "0"), strings.TrimLeft(b, "0")
	if len(a) != len(b) {
		if len(a) < len(b) {
			return -1
		}
		return 1
	}
	return strings.Compare(a, b)
}

// compareUTF16 compares as Java's String.compareTo (UTF-16 code units), or
// as compareToIgnoreCase when fold is set.
func compareUTF16(a, b string, fold bool) int {
	x, y := utf16.Encode([]rune(a)), utf16.Encode([]rune(b))
	for i := 0; i < min(len(x), len(y)); i++ {
		c, d := x[i], y[i]
		if c == d {
			continue
		}
		if fold {
			c, d = foldUnit(c), foldUnit(d)
			if c == d {
				continue
			}
		}
		if c < d {
			return -1
		}
		return 1
	}
	switch {
	case len(x) < len(y):
		return -1
	case len(x) > len(y):
		return 1
	}
	return 0
}

// foldUnit is Java's per-character fold: upper case, then lower case.
func foldUnit(u uint16) uint16 {
	r := unicode.ToLower(unicode.ToUpper(rune(u)))
	if r > 0xFFFF {
		return u
	}
	return uint16(r)
}
