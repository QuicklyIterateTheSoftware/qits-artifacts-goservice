package gogc

import (
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/gomod"
)

// This file is a port of the Java service's own go.mod reader
// (GoKeepClosure.requires and tokens), rule for rule. It is strict on
// purpose: a requirement that a reader skipped would drop out of the keep
// closure, and the GC would then delete a version that is still required.
// So everything it does not fully understand is an error.

// verbs are the go.mod directives this reader knows.
var verbs = map[string]bool{
	"module": true, "go": true, "toolchain": true, "godebug": true, "require": true,
	"exclude": true, "replace": true, "retract": true, "tool": true, "ignore": true,
}

// javaRequires returns the require directives of a go.mod, in file order:
// the single-line form and the block form, strings decoded, comments
// dropped. The lines of the other directives must lex; their content is not
// used. The error text is the Java service's.
func javaRequires(goMod string) ([]gomod.Coordinate, error) {
	requires := []gomod.Coordinate{}
	block := ""
	for i, raw := range javaLines(goMod) {
		number := i + 1
		tokens, err := lex([]rune(raw), number)
		if err != nil {
			return nil, err
		}
		if len(tokens) == 0 {
			continue
		}
		if block != "" {
			if len(tokens) == 1 && tokens[0] == ")" {
				block = ""
				continue
			}
			if hasParenthesis(tokens) {
				return nil, fmt.Errorf("line %d: a parenthesis inside a block", number)
			}
			if block == "require" {
				r, err := requirement(tokens, number)
				if err != nil {
					return nil, err
				}
				requires = append(requires, r)
			}
			continue
		}
		verb, rest := tokens[0], tokens[1:]
		if !verbs[verb] {
			return nil, fmt.Errorf("line %d: unknown directive '%s'", number, verb)
		}
		if len(rest) == 1 && rest[0] == "(" {
			block = verb
			continue
		}
		if hasParenthesis(rest) {
			return nil, fmt.Errorf("line %d: a parenthesis this does not read", number)
		}
		if verb == "require" {
			r, err := requirement(rest, number)
			if err != nil {
				return nil, err
			}
			requires = append(requires, r)
		}
	}
	if block != "" {
		return nil, fmt.Errorf("a %s block is not closed", block)
	}
	return requires, nil
}

// javaLines splits at every line break Java's \R knows: CR LF, LF, CR,
// vertical tab, form feed, NEL, and the Unicode line and paragraph
// separators.
func javaLines(text string) []string {
	var lines []string
	start := 0
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		switch r {
		case '\r':
			lines = append(lines, text[start:i])
			if strings.HasPrefix(text[i+size:], "\n") {
				size++
			}
			start = i + size
		case '\n', '\v', '\f', 0x85, 0x2028, 0x2029:
			lines = append(lines, text[start:i])
			start = i + size
		}
		i += size
	}
	return append(lines, text[start:])
}

func hasParenthesis(tokens []string) bool {
	for _, t := range tokens {
		if t == "(" || t == ")" {
			return true
		}
	}
	return false
}

func requirement(tokens []string, number int) (gomod.Coordinate, error) {
	if len(tokens) != 2 {
		return gomod.Coordinate{}, fmt.Errorf("line %d: a require is not <module> <version>: [%s]", number, strings.Join(tokens, ", "))
	}
	module, version := tokens[0], tokens[1]
	if why := gomod.CheckModulePath(module); why != "" {
		return gomod.Coordinate{}, fmt.Errorf("line %d: invalid module path '%s': %s", number, module, why)
	}
	if _, ok := gomod.ParseVersion(version); !ok {
		return gomod.Coordinate{}, fmt.Errorf("line %d: '%s' is not a canonical semantic version", number, version)
	}
	return gomod.Coordinate{Module: module, Version: version}, nil
}

// lex returns one line's tokens: bare words, decoded strings, and "(" and
// ")" as tokens of their own. A "//" outside a string ends the line. A
// string that is not closed on its line is an error.
func lex(line []rune, number int) ([]string, error) {
	var tokens []string
	n := len(line)
	comment := func(i int) bool { return line[i] == '/' && i+1 < n && line[i+1] == '/' }
	for i := 0; i < n; {
		c := line[i]
		switch {
		case c == ' ' || c == '\t' || c == '\r' || c == 0xFEFF /* a byte order mark */ :
			i++
		case comment(i):
			return tokens, nil
		case c == '(' || c == ')':
			tokens = append(tokens, string(c))
			i++
		case c == '`':
			end := -1
			for j := i + 1; j < n; j++ {
				if line[j] == '`' {
					end = j
					break
				}
			}
			if end < 0 {
				return nil, fmt.Errorf("line %d: a raw string is not closed", number)
			}
			tokens = append(tokens, string(line[i+1:end]))
			i = end + 1
		case c == '"':
			value, next, err := interpreted(line, i+1, number)
			if err != nil {
				return nil, err
			}
			tokens = append(tokens, value)
			i = next
		default:
			start := i
			for i < n {
				d := line[i]
				if d == ' ' || d == '\t' || d == '\r' || d == '(' || d == ')' || d == '"' || d == '`' || comment(i) {
					break
				}
				if d <= 0x1F || d >= 0x7F && d <= 0x9F { // Character.isISOControl
					return nil, fmt.Errorf("line %d: a control character", number)
				}
				i++
			}
			tokens = append(tokens, string(line[start:i]))
		}
	}
	return tokens, nil
}

// interpreted decodes a Go interpreted string from i, after its quote. It
// returns the value and the index after the closing quote.
func interpreted(line []rune, i, number int) (string, int, error) {
	var out strings.Builder
	n := len(line)
	for i < n {
		c := line[i]
		if c == '"' {
			return out.String(), i + 1, nil
		}
		if c != '\\' {
			out.WriteRune(c)
			i++
			continue
		}
		if i+1 >= n {
			break
		}
		e := line[i+1]
		simple := map[rune]rune{'a': '\a', 'b': '\b', 'f': '\f', 'n': '\n', 'r': '\r', 't': '\t', 'v': '\v', '\\': '\\', '"': '"'}
		if r, ok := simple[e]; ok {
			out.WriteRune(r)
			i += 2
			continue
		}
		if digits, ok := map[rune]int{'x': 2, 'u': 4, 'U': 8}[e]; ok {
			r, err := hexEscape(line, i+2, digits, number)
			if err != nil {
				return "", 0, err
			}
			out.WriteRune(r)
			i += 2 + digits
			continue
		}
		// An octal escape needs its three digits and one more character
		// after them (the closing quote at least), as in the Java reader.
		if e < '0' || e > '7' || i+3 >= n {
			return "", 0, fmt.Errorf("line %d: unknown escape \\%c", number, e)
		}
		value, err := strconv.ParseUint(string(line[i+1:i+4]), 8, 16)
		if err != nil || !allIn(line[i+1:i+4], "01234567") || value > 255 {
			return "", 0, fmt.Errorf("line %d: a bad octal escape", number)
		}
		out.WriteRune(rune(value))
		i += 4
	}
	return "", 0, fmt.Errorf("line %d: a quoted string is not closed", number)
}

func hexEscape(line []rune, from, digits, number int) (rune, error) {
	if from+digits > len(line) {
		return 0, fmt.Errorf("line %d: a short hex escape", number)
	}
	text := line[from : from+digits]
	if !allIn(text, "0123456789abcdefABCDEF") {
		return 0, fmt.Errorf("line %d: a bad hex escape", number)
	}
	value, _ := strconv.ParseUint(string(text), 16, 64)
	if value > utf8.MaxRune || value >= 0xD800 && value <= 0xDFFF {
		return 0, fmt.Errorf("line %d: an escape outside Unicode", number)
	}
	return rune(value), nil
}

func allIn(text []rune, set string) bool {
	for _, r := range text {
		if !strings.ContainsRune(set, r) {
			return false
		}
	}
	return true
}
