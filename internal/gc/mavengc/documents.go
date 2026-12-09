package mavengc

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

// The readers of the two small documents beside a pom: the CycloneDX SBOM
// and the Quarkus extension descriptor. And the text rules of the Java
// service that the closure depends on (trim, blank, string order).

// sbomComponents returns every Maven coordinate a CycloneDX JSON document
// names, nested components included, in document order.
//
// A component with a purl is read from the purl, and only when the purl is
// pkg:maven: an npm component has a group and a name too. A component with
// no purl counts when it has a group, a name and a version. Nothing else of
// the document is read (not "dependencies", not "metadata.component").
//
// Differences from the Java reader (Jackson), all on the keep side: text
// after the document, a byte order mark and UTF-16 are an error here (the
// caller then keeps everything); Jackson reads them.
func sbomComponents(document []byte) ([]string, error) {
	var root map[string]json.RawMessage
	if json.Valid(document) && !bytes.HasPrefix(bytes.TrimLeft(document, " \t\r\n"), []byte("{")) {
		return nil, errors.New("java.lang.IllegalArgumentException: not a JSON object")
	}
	if err := json.Unmarshal(document, &root); err != nil {
		return nil, err
	}
	if root == nil {
		return nil, errors.New("java.lang.IllegalArgumentException: not a JSON object")
	}
	found := []string{}
	seen := map[string]struct{}{}
	if err := collect(root["components"], &found, seen); err != nil {
		return nil, err
	}
	return found, nil
}

func collect(components json.RawMessage, found *[]string, seen map[string]struct{}) error {
	if len(components) == 0 || components[0] != '[' {
		return nil
	}
	var list []json.RawMessage
	if err := json.Unmarshal(components, &list); err != nil {
		return err
	}
	for _, raw := range list {
		if len(raw) == 0 || raw[0] != '{' {
			continue
		}
		// A map, not a struct: Go matches struct fields without regard to
		// case, and "PURL" is not "purl" to the Java reader.
		var component map[string]json.RawMessage
		if err := json.Unmarshal(raw, &component); err != nil {
			return err
		}
		coordinate := ""
		if purl, isText := jsonText(component["purl"]); isText {
			coordinate = fromPurl(purl)
		} else {
			group, _ := jsonText(component["group"])
			name, _ := jsonText(component["name"])
			version, _ := jsonText(component["version"])
			coordinate = join(group, name, version)
		}
		if coordinate != "" {
			if _, has := seen[coordinate]; !has {
				seen[coordinate] = struct{}{}
				*found = append(*found, coordinate)
			}
		}
		if err := collect(component["components"], found, seen); err != nil {
			return err
		}
	}
	return nil
}

// jsonText decodes a JSON string value and trims it. ok is false for a
// missing value and for a value that is not a string.
func jsonText(raw json.RawMessage) (string, bool) {
	var s string
	if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &s) != nil {
		return "", false
	}
	return javaTrim(s), true
}

// fromPurl turns pkg:maven/<group>/<name>@<version>[?...][#...] into
// group:name:version. It returns "" for any other purl.
func fromPurl(purl string) string {
	rest, isMaven := strings.CutPrefix(purl, "pkg:maven/")
	if !isMaven {
		return ""
	}
	if cut := strings.IndexAny(rest, "?#"); cut >= 0 {
		rest = rest[:cut]
	}
	at := strings.LastIndexByte(rest, '@')
	if at < 0 {
		return ""
	}
	path := rest[:at]
	slash := strings.LastIndexByte(path, '/')
	if slash < 0 {
		return ""
	}
	return join(percentDecoded(path[:slash]), percentDecoded(path[slash+1:]), percentDecoded(rest[at+1:]))
}

// percentDecoded decodes %XX as a purl writes it. A "+" stays a "+". A "%"
// that two hex digits do not follow stays as it is. As in the Java reader,
// a "%XX" at the very end of the text needs one more character after it to
// count.
func percentDecoded(text string) string {
	if !strings.Contains(text, "%") {
		return text
	}
	out := make([]byte, 0, len(text))
	for i := 0; i < len(text); i++ {
		if text[i] == '%' && i+2 < len(text) {
			if high, low := hexDigit(text[i+1]), hexDigit(text[i+2]); high >= 0 && low >= 0 {
				out = append(out, byte(high*16+low))
				i += 2
				continue
			}
		}
		out = append(out, text[i])
	}
	return strings.ToValidUTF8(string(out), "�")
}

func hexDigit(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10
	}
	return -1
}

// errMalformedEscape is Java's failure for a bad \uXXXX in a properties file.
var errMalformedEscape = errors.New(`java.lang.IllegalArgumentException: Malformed \uxxxx encoding.`)

// loadProperties reads a Java .properties file as java.util.Properties.load
// does from a byte stream: the bytes are ISO-8859-1, a line that ends with a
// backslash goes on in the next line, "#" and "!" start a comment line, the
// key ends at the first "=", ":" or blank that no backslash precedes, and
// \t \n \r \f \uXXXX are escapes. The last value of a key wins.
func loadProperties(data []byte) (map[string]string, error) {
	properties := map[string]string{}
	// The state of Java's line reader.
	var line []rune
	skipWhiteSpace, isNewLine := true, true
	appendedLineBegin, precedingBackslash, isCommentLine, skipLF := false, false, false, false
	flush := func() error {
		key, value, err := splitProperty(line)
		line = line[:0]
		if err != nil {
			return err
		}
		properties[key] = value
		return nil
	}
	for _, b := range data {
		c := rune(b) // ISO-8859-1: one byte is one character
		if skipLF {
			skipLF = false
			if c == '\n' {
				continue
			}
		}
		if skipWhiteSpace {
			if c == ' ' || c == '\t' || c == '\f' {
				continue
			}
			if !appendedLineBegin && (c == '\r' || c == '\n') {
				continue
			}
			skipWhiteSpace, appendedLineBegin = false, false
		}
		if isNewLine {
			isNewLine = false
			if c == '#' || c == '!' {
				isCommentLine = true
				continue
			}
		}
		if c != '\n' && c != '\r' {
			if isCommentLine {
				continue
			}
			line = append(line, c)
			if c == '\\' {
				precedingBackslash = !precedingBackslash
			} else {
				precedingBackslash = false
			}
			continue
		}
		// The end of a line.
		if isCommentLine || len(line) == 0 {
			isCommentLine, isNewLine, skipWhiteSpace = false, true, true
			line = line[:0]
			continue
		}
		if precedingBackslash {
			line = line[:len(line)-1]
			skipWhiteSpace, appendedLineBegin, precedingBackslash = true, true, false
			if c == '\r' {
				skipLF = true
			}
			continue
		}
		if err := flush(); err != nil {
			return nil, err
		}
		isNewLine, skipWhiteSpace = true, true
	}
	if len(line) > 0 && !isCommentLine {
		if precedingBackslash {
			line = line[:len(line)-1]
		}
		if err := flush(); err != nil {
			return nil, err
		}
	}
	return properties, nil
}

// splitProperty cuts one logical line into key and value.
func splitProperty(line []rune) (key, value string, err error) {
	limit := len(line)
	keyLen, valueStart := 0, limit
	hasSep, precedingBackslash := false, false
	for keyLen < limit {
		c := line[keyLen]
		if (c == '=' || c == ':') && !precedingBackslash {
			valueStart, hasSep = keyLen+1, true
			break
		} else if (c == ' ' || c == '\t' || c == '\f') && !precedingBackslash {
			valueStart = keyLen + 1
			break
		}
		if c == '\\' {
			precedingBackslash = !precedingBackslash
		} else {
			precedingBackslash = false
		}
		keyLen++
	}
	for valueStart < limit {
		c := line[valueStart]
		if c != ' ' && c != '\t' && c != '\f' {
			if !hasSep && (c == '=' || c == ':') {
				hasSep = true
			} else {
				break
			}
		}
		valueStart++
	}
	if key, err = unescapeProperty(line[:keyLen]); err != nil {
		return "", "", err
	}
	if value, err = unescapeProperty(line[valueStart:]); err != nil {
		return "", "", err
	}
	return key, value, nil
}

func unescapeProperty(in []rune) (string, error) {
	var out []uint16
	for i := 0; i < len(in); i++ {
		c := in[i]
		if c != '\\' || i+1 >= len(in) {
			out = append(out, uint16(c))
			continue
		}
		i++
		switch c = in[i]; c {
		case 'u':
			if i+4 >= len(in) {
				return "", errMalformedEscape
			}
			value := 0
			for _, h := range in[i+1 : i+5] {
				d := -1
				if h < 128 {
					d = hexDigit(byte(h))
				}
				if d < 0 {
					return "", errMalformedEscape
				}
				value = value<<4 + d
			}
			out = append(out, uint16(value))
			i += 4
		case 't':
			out = append(out, '\t')
		case 'r':
			out = append(out, '\r')
		case 'n':
			out = append(out, '\n')
		case 'f':
			out = append(out, '\f')
		default:
			out = append(out, uint16(c))
		}
	}
	return string(utf16.Decode(out)), nil
}

// javaTrim is Java's String.trim: it cuts every character up to U+0020 from
// both ends. (Go's TrimSpace also cuts U+0085 and U+00A0.)
func javaTrim(s string) string {
	return strings.TrimFunc(s, func(r rune) bool { return r <= ' ' })
}

// javaBlank is Java's String.isBlank: empty, or only white space as
// Character.isWhitespace defines it.
func javaBlank(s string) bool {
	for _, r := range s {
		if !javaWhitespace(r) {
			return false
		}
	}
	return true
}

func javaWhitespace(r rune) bool {
	switch r {
	case '\t', '\n', '\u000B', '\f', '\r', '\u001C', '\u001D', '\u001E', '\u001F':
		return true
	case ' ', ' ', ' ':
		return false
	}
	return unicode.In(r, unicode.Zs, unicode.Zl, unicode.Zp)
}

// compareUTF16 compares two texts as Java's String.compareTo does: by
// UTF-16 code unit.
func compareUTF16(a, b string) int {
	if a == b {
		return 0
	}
	ascii := func(s string) bool {
		for i := 0; i < len(s); i++ {
			if s[i] >= utf8.RuneSelf {
				return false
			}
		}
		return true
	}
	if ascii(a) && ascii(b) {
		return strings.Compare(a, b)
	}
	x, y := utf16.Encode([]rune(a)), utf16.Encode([]rune(b))
	for i := 0; i < len(x) && i < len(y); i++ {
		if x[i] != y[i] {
			if x[i] < y[i] {
				return -1
			}
			return 1
		}
	}
	switch {
	case len(x) < len(y):
		return -1
	case len(x) > len(y):
		return 1
	}
	return 0
}

// bounded cuts a text for a report line: at most 200 UTF-16 units, then "…".
func bounded(text string) string {
	units := utf16.Encode([]rune(text))
	if len(units) <= 200 {
		return text
	}
	return string(utf16.Decode(units[:200])) + "…"
}
