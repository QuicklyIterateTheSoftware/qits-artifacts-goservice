package npm

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// A small JSON tree that keeps what encoding/json loses and the Java
// service keeps: the order of an object's keys and the text of a number.
// The writer escapes as Jackson does (only the quote, the backslash and
// control characters), so a stored manifest and a packument have the same
// bytes as in the Java service.
//
// The reader can hand one string to a function instead of keeping it: the
// publish route streams the base64 tarball out of the document that way.

type kind byte

const (
	kNull kind = iota
	kBool
	kNumber
	kString
	kArray
	kObject
	kStream // a string that was handed to the stream hook; ref says what became of it
)

type node struct {
	kind kind
	b    bool
	s    string // the string; for a number its text as written
	arr  []node
	obj  *object
	ref  any
}

// object keeps its keys in the order of first appearance. A key set twice
// keeps its place and takes the last value, as Jackson's ObjectNode does.
type object struct {
	keys []string
	vals map[string]node
}

func newObject() *object { return &object{vals: map[string]node{}} }

func (o *object) set(key string, v node) {
	if _, ok := o.vals[key]; !ok {
		o.keys = append(o.keys, key)
	}
	o.vals[key] = v
}

// get returns the member, or a node of kind kNull with ok false.
func (o *object) get(key string) (node, bool) {
	if o == nil {
		return node{}, false
	}
	v, ok := o.vals[key]
	return v, ok
}

func (o *object) len() int {
	if o == nil {
		return 0
	}
	return len(o.keys)
}

func str(s string) node { return node{kind: kString, s: s} }

// member is n[key] when n is an object, else a missing node.
func (n node) member(key string) (node, bool) {
	if n.kind != kObject {
		return node{}, false
	}
	return n.obj.get(key)
}

// text is Jackson's path(key).asText(null): a string's value, a number's
// text, "true" or "false"; "" for an object or array; ok false for null and
// for a missing member.
func (n node) text(key string) (string, bool) {
	v, ok := n.member(key)
	if !ok {
		return "", false
	}
	switch v.kind {
	case kString, kNumber:
		return v.s, true
	case kBool:
		if v.b {
			return "true", true
		}
		return "false", true
	case kNull:
		return "", false
	}
	return "", true
}

// --- writing ---

const hexUpper = "0123456789ABCDEF"

func writeString(b *bytes.Buffer, s string) {
	b.WriteByte('"')
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x20 && c != '"' && c != '\\' {
			continue
		}
		b.WriteString(s[start:i])
		start = i + 1
		switch c {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\b':
			b.WriteString(`\b`)
		case '\t':
			b.WriteString(`\t`)
		case '\n':
			b.WriteString(`\n`)
		case '\f':
			b.WriteString(`\f`)
		case '\r':
			b.WriteString(`\r`)
		default:
			b.WriteString(`\u00`)
			b.WriteByte(hexUpper[c>>4])
			b.WriteByte(hexUpper[c&0xf])
		}
	}
	b.WriteString(s[start:])
	b.WriteByte('"')
}

// write appends n as compact JSON.
func (n node) write(b *bytes.Buffer) {
	switch n.kind {
	case kNull, kStream:
		b.WriteString("null")
	case kBool:
		if n.b {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case kNumber:
		b.WriteString(n.s)
	case kString:
		writeString(b, n.s)
	case kArray:
		b.WriteByte('[')
		for i, v := range n.arr {
			if i > 0 {
				b.WriteByte(',')
			}
			v.write(b)
		}
		b.WriteByte(']')
	case kObject:
		b.WriteByte('{')
		for i, k := range n.obj.keys {
			if i > 0 {
				b.WriteByte(',')
			}
			writeString(b, k)
			b.WriteByte(':')
			n.obj.vals[k].write(b)
		}
		b.WriteByte('}')
	}
}

func (n node) compact() string {
	var b bytes.Buffer
	n.write(&b)
	return b.String()
}

// errorBody is {"error":"<message>"} as the Java service writes it.
func errorBody(message string) []byte {
	var b bytes.Buffer
	b.WriteString(`{"error":`)
	writeString(&b, message)
	b.WriteByte('}')
	return b.Bytes()
}

// --- reading ---

var (
	errSyntax = errors.New("npm: not valid JSON")
	// errEmpty: the input had no value at all (only white space, or nothing).
	errEmpty = errors.New("npm: no JSON value")
)

// maxDepth is Jackson's default nesting limit.
const maxDepth = 1000

// streamHook is asked for every string value. path holds the keys that lead
// to it ("" for an array level never matches a key, see arrayLevel). When it
// returns a function, the reader calls it with the string's decoded bytes as
// a stream and stores the function's result in the tree in place of the
// string. The function need not read to the end.
type streamHook func(path []string) func(r io.Reader) any

const arrayLevel = "\x00[]"

type jsonReader struct {
	r    *bufio.Reader
	hook streamHook
	path []string
	// readErr is an error of the source itself (not of the JSON): the
	// caller answers it differently from a syntax error.
	readErr error
}

// parseJSON reads one value from data. Text after the value is ignored, as
// Jackson's readTree ignores it.
func parseJSON(data []byte) (node, error) {
	return readJSON(bytes.NewReader(data), nil)
}

// readJSON reads one value from r. On a failed read of r the error is that
// read's error; bad JSON is errSyntax; no value at all is errEmpty.
func readJSON(r io.Reader, hook streamHook) (node, error) {
	jr := &jsonReader{r: bufio.NewReaderSize(r, 64<<10), hook: hook}
	c, err := jr.skipSpace()
	if err != nil {
		if jr.readErr != nil {
			return node{}, jr.readErr
		}
		return node{}, errEmpty
	}
	n, err := jr.value(c, 0)
	if err != nil {
		if jr.readErr != nil {
			return node{}, jr.readErr
		}
		return node{}, errSyntax
	}
	return n, nil
}

func (jr *jsonReader) byte() (byte, error) {
	c, err := jr.r.ReadByte()
	if err != nil && err != io.EOF {
		jr.readErr = err
	}
	return c, err
}

func (jr *jsonReader) skipSpace() (byte, error) {
	for {
		c, err := jr.byte()
		if err != nil {
			return 0, err
		}
		if c != ' ' && c != '\t' && c != '\n' && c != '\r' {
			return c, nil
		}
	}
}

func (jr *jsonReader) value(c byte, depth int) (node, error) {
	switch {
	case c == '{':
		return jr.object(depth + 1)
	case c == '[':
		return jr.array(depth + 1)
	case c == '"':
		if jr.hook != nil {
			if take := jr.hook(jr.path); take != nil {
				return jr.stream(take)
			}
		}
		s, err := jr.string()
		return str(s), err
	case c == 't':
		return node{kind: kBool, b: true}, jr.literal("rue")
	case c == 'f':
		return node{kind: kBool}, jr.literal("alse")
	case c == 'n':
		return node{}, jr.literal("ull")
	case c == '-' || (c >= '0' && c <= '9'):
		return jr.number(c)
	}
	return node{}, errSyntax
}

func (jr *jsonReader) literal(rest string) error {
	for i := 0; i < len(rest); i++ {
		c, err := jr.byte()
		if err != nil || c != rest[i] {
			return errSyntax
		}
	}
	return nil
}

func (jr *jsonReader) object(depth int) (node, error) {
	if depth > maxDepth {
		return node{}, errSyntax
	}
	o := newObject()
	c, err := jr.skipSpace()
	if err != nil {
		return node{}, errSyntax
	}
	if c == '}' {
		return node{kind: kObject, obj: o}, nil
	}
	for {
		if c != '"' {
			return node{}, errSyntax
		}
		key, err := jr.string()
		if err != nil {
			return node{}, err
		}
		if c, err = jr.skipSpace(); err != nil || c != ':' {
			return node{}, errSyntax
		}
		if c, err = jr.skipSpace(); err != nil {
			return node{}, errSyntax
		}
		jr.path = append(jr.path, key)
		v, err := jr.value(c, depth)
		jr.path = jr.path[:len(jr.path)-1]
		if err != nil {
			return node{}, err
		}
		o.set(key, v)
		if c, err = jr.skipSpace(); err != nil {
			return node{}, errSyntax
		}
		if c == '}' {
			return node{kind: kObject, obj: o}, nil
		}
		if c != ',' {
			return node{}, errSyntax
		}
		if c, err = jr.skipSpace(); err != nil {
			return node{}, errSyntax
		}
	}
}

func (jr *jsonReader) array(depth int) (node, error) {
	if depth > maxDepth {
		return node{}, errSyntax
	}
	arr := []node{}
	c, err := jr.skipSpace()
	if err != nil {
		return node{}, errSyntax
	}
	if c == ']' {
		return node{kind: kArray, arr: arr}, nil
	}
	jr.path = append(jr.path, arrayLevel)
	defer func() { jr.path = jr.path[:len(jr.path)-1] }()
	for {
		v, err := jr.value(c, depth)
		if err != nil {
			return node{}, err
		}
		arr = append(arr, v)
		if c, err = jr.skipSpace(); err != nil {
			return node{}, errSyntax
		}
		if c == ']' {
			return node{kind: kArray, arr: arr}, nil
		}
		if c != ',' {
			return node{}, errSyntax
		}
		if c, err = jr.skipSpace(); err != nil {
			return node{}, errSyntax
		}
	}
}

// number reads a number by the JSON grammar and keeps its text.
func (jr *jsonReader) number(first byte) (node, error) {
	var b strings.Builder
	b.WriteByte(first)
	for {
		c, err := jr.r.ReadByte()
		if err != nil {
			if err != io.EOF {
				jr.readErr = err
				return node{}, err
			}
			break
		}
		if (c >= '0' && c <= '9') || c == '.' || c == 'e' || c == 'E' || c == '+' || c == '-' {
			b.WriteByte(c)
			continue
		}
		_ = jr.r.UnreadByte()
		break
	}
	s := b.String()
	if !validNumber(s) {
		return node{}, errSyntax
	}
	return node{kind: kNumber, s: s}, nil
}

func validNumber(s string) bool {
	i := 0
	if i < len(s) && s[i] == '-' {
		i++
	}
	digits := func() bool {
		start := i
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
		return i > start
	}
	switch {
	case i < len(s) && s[i] == '0':
		i++
	case !digits():
		return false
	}
	if i < len(s) && s[i] == '.' {
		i++
		if !digits() {
			return false
		}
	}
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		i++
		if i < len(s) && (s[i] == '+' || s[i] == '-') {
			i++
		}
		if !digits() {
			return false
		}
	}
	return i == len(s)
}

// string reads the rest of a string whose opening quote was read.
func (jr *jsonReader) string() (string, error) {
	sr := &stringReader{jr: jr}
	var b strings.Builder
	if _, err := io.Copy(&b, sr); err != nil {
		return "", err
	}
	return b.String(), nil
}

// stream hands the rest of a string to take, then skips what take left.
func (jr *jsonReader) stream(take func(io.Reader) any) (node, error) {
	sr := &stringReader{jr: jr}
	ref := take(sr)
	if _, err := io.Copy(io.Discard, sr); err != nil {
		return node{}, err
	}
	return node{kind: kStream, ref: ref}, nil
}

// stringReader gives a JSON string's content, unescaped, up to the closing
// quote. It then returns io.EOF. Any other error is final.
type stringReader struct {
	jr   *jsonReader
	done bool
	err  error
	// pending holds bytes of an escape that did not fit the caller's buffer.
	pending []byte
}

func (s *stringReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	n := 0
	for n < len(p) {
		if len(s.pending) > 0 {
			c := copy(p[n:], s.pending)
			s.pending = s.pending[c:]
			n += c
			continue
		}
		if s.err != nil || s.done {
			break
		}
		c, err := s.jr.byte()
		if err != nil {
			s.err = errSyntax // the input ended inside the string
			if s.jr.readErr != nil {
				s.err = s.jr.readErr
			}
			break
		}
		switch {
		case c == '"':
			s.done = true
		case c == '\\':
			s.pending, s.err = s.escape()
		case c < 0x20:
			s.err = errSyntax
		default:
			p[n] = c
			n++
		}
	}
	if n > 0 {
		return n, nil
	}
	if s.err != nil {
		return 0, s.err
	}
	return 0, io.EOF
}

func (s *stringReader) escape() ([]byte, error) {
	c, err := s.jr.byte()
	if err != nil {
		return nil, errSyntax
	}
	switch c {
	case '"', '\\', '/':
		return []byte{c}, nil
	case 'b':
		return []byte{'\b'}, nil
	case 'f':
		return []byte{'\f'}, nil
	case 'n':
		return []byte{'\n'}, nil
	case 'r':
		return []byte{'\r'}, nil
	case 't':
		return []byte{'\t'}, nil
	case 'u':
		r, err := s.hex4()
		if err != nil {
			return nil, err
		}
		if utf16.IsSurrogate(r) {
			// A high surrogate takes the \uXXXX that follows it.
			if next, _ := s.jr.r.Peek(2); len(next) == 2 && next[0] == '\\' && next[1] == 'u' {
				_, _ = s.jr.r.Discard(2)
				low, err := s.hex4()
				if err != nil {
					return nil, err
				}
				if pair := utf16.DecodeRune(r, low); pair != utf8.RuneError {
					return utf8.AppendRune(nil, pair), nil
				}
				return append(utf8.AppendRune(nil, utf8.RuneError), utf8.AppendRune(nil, low)...), nil
			}
			r = utf8.RuneError
		}
		return utf8.AppendRune(nil, r), nil
	}
	return nil, errSyntax
}

func (s *stringReader) hex4() (rune, error) {
	var r rune
	for range 4 {
		c, err := s.jr.byte()
		if err != nil {
			return 0, errSyntax
		}
		switch {
		case c >= '0' && c <= '9':
			r = r<<4 | rune(c-'0')
		case c >= 'a' && c <= 'f':
			r = r<<4 | rune(c-'a'+10)
		case c >= 'A' && c <= 'F':
			r = r<<4 | rune(c-'A'+10)
		default:
			return 0, errSyntax
		}
	}
	return r, nil
}
