package gomod

import (
	"math"
	"strconv"
	"strings"
)

func itoa(n int) string { return strconv.Itoa(n) }

// Escape writes a module path or version in its wire form: each upper-case
// letter X travels as "!x".
func Escape(decoded string) string {
	var b strings.Builder
	for i := 0; i < len(decoded); i++ {
		if c := decoded[i]; c >= 'A' && c <= 'Z' {
			b.WriteByte('!')
			b.WriteByte(c + 'a' - 'A')
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// Unescape reads the wire form. ok is false for a bare upper-case letter, a
// "!" at the end, or a "!" before anything but a-z.
func Unescape(escaped string) (decoded string, ok bool) {
	var b strings.Builder
	for i := 0; i < len(escaped); i++ {
		c := escaped[i]
		switch {
		case c >= 'A' && c <= 'Z':
			return "", false
		case c == '!':
			i++
			if i >= len(escaped) || escaped[i] < 'a' || escaped[i] > 'z' {
				return "", false
			}
			b.WriteByte(escaped[i] - ('a' - 'A'))
		default:
			b.WriteByte(c)
		}
	}
	return b.String(), true
}

// CheckModulePath says why a decoded module path is not valid, or "" when it
// is. The sentences are the Java service's.
func CheckModulePath(path string) string {
	if path == "" {
		return "empty module path"
	}
	if len(path) > 1024 {
		return "module path longer than 1024 characters"
	}
	if strings.HasPrefix(path, "/") || strings.HasSuffix(path, "/") {
		return "leading or trailing slash"
	}
	elements := strings.Split(path, "/")
	for _, e := range elements {
		if why := checkElement(e); why != "" {
			return why + " in element '" + e + "'"
		}
	}
	first := elements[0]
	if !strings.Contains(first, ".") {
		return "the first path element '" + first + "' has no dot; it must be a host name"
	}
	if strings.HasPrefix(first, "-") {
		return "the first path element '" + first + "' starts with a dash"
	}
	for i := 0; i < len(first); i++ {
		c := first[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '.' || c == '-') {
			return "the first path element '" + first + "' may hold only a-z, 0-9, '.' and '-'"
		}
	}
	if majorSuffix(path) == -1 {
		return "invalid major version suffix (must be /v2 or higher, no leading zero)"
	}
	return ""
}

func checkElement(e string) string {
	switch {
	case e == "":
		return "empty path element"
	case e == "." || e == "..":
		return "dot path element"
	case strings.HasPrefix(e, ".") || strings.HasSuffix(e, "."):
		return "leading or trailing dot"
	}
	for _, c := range e {
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '.' || c == '_' || c == '~'
		if !ok {
			return "invalid character '" + string(c) + "'"
		}
	}
	return ""
}

// majorSuffix reads the /vN tail of a module path: N (2 or more), 0 for no
// suffix, -1 for a malformed one (/v0, /v1, a leading zero, too long).
func majorSuffix(path string) int {
	i := len(path)
	for i > 0 && path[i-1] >= '0' && path[i-1] <= '9' {
		i--
	}
	if i <= 1 || i == len(path) || path[i-1] != 'v' || path[i-2] != '/' {
		return 0
	}
	digits := path[i:]
	if strings.HasPrefix(digits, "0") || digits == "1" {
		return -1
	}
	n, err := strconv.ParseInt(digits, 10, 64)
	if err != nil || n > math.MaxInt32 {
		return -1
	}
	return int(n)
}

// isUnder says whether path is the prefix or below it. An empty prefix has
// nothing under it.
func isUnder(path, prefix string) bool {
	if strings.TrimSpace(prefix) == "" {
		return false
	}
	prefix = strings.TrimSuffix(prefix, "/")
	return path == prefix || strings.HasPrefix(path, prefix+"/")
}

// The kinds of request below /artifacts/go/<repository>/.
const (
	kindList   = "list"
	kindLatest = "latest"
	kindSumdb  = "sumdb"
	KindInfo   = "info"
	KindMod    = "mod"
	KindZip    = "zip"
)

// request is a parsed tail. module and version are in their wire form.
type request struct{ kind, module, version string }

func (r request) isFile() bool { return r.kind == KindInfo || r.kind == KindMod || r.kind == KindZip }

// parseTail reads the part after the repository. ok is false when it names
// no GOPROXY request.
func parseTail(path string) (request, bool) {
	if path == "" {
		return request{}, false
	}
	if rest, found := strings.CutPrefix(path, "sumdb/"); found {
		slash := strings.IndexByte(rest, '/')
		if slash <= 0 || slash == len(rest)-1 {
			return request{}, false
		}
		return request{kindSumdb, rest[:slash], rest[slash+1:]}, true
	}
	if module, found := strings.CutSuffix(path, "/@latest"); found {
		if module == "" {
			return request{}, false
		}
		return request{kindLatest, module, ""}, true
	}
	at := strings.LastIndex(path, "/@v/")
	if at <= 0 {
		return request{}, false
	}
	module, file := path[:at], path[at+len("/@v/"):]
	if file == "list" {
		return request{kindList, module, ""}, true
	}
	for _, kind := range []string{KindInfo, KindMod, KindZip} {
		if version, found := strings.CutSuffix(file, "."+kind); found && version != "" {
			if strings.Contains(version, "/") {
				return request{}, false
			}
			return request{kind, module, version}, true
		}
	}
	return request{}, false
}
