package blobs

import (
	"bytes"
	"encoding/binary"
	"strconv"
	"strings"
	"unicode"
)

func itoa(n int) string { return strconv.Itoa(n) }

// sniffBytes is how much of the body decides the media type.
const sniffBytes = 32

// sniff decides the media type from the first bytes and the Content-Type
// claim, as the Java service does (14.1.5). "" means no type.
func sniff(head []byte, claim string) string {
	switch {
	case bytes.HasPrefix(head, []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}):
		return "image/png"
	case bytes.HasPrefix(head, []byte("GIF87a")), bytes.HasPrefix(head, []byte("GIF89a")):
		return "image/gif"
	case bytes.HasPrefix(head, []byte{0xff, 0xd8, 0xff}):
		return "image/jpeg"
	case bytes.HasPrefix(head, []byte{0x1a, 0x45, 0xdf, 0xa3}):
		return "video/webm"
	case len(head) >= 8 && string(head[4:8]) == "ftyp":
		return "video/mp4"
	case bytes.HasPrefix(head, []byte("wOF2")):
		return "font/woff2"
	}
	if i := strings.IndexByte(claim, ';'); i >= 0 {
		claim = claim[:i]
	}
	claim = strings.ToLower(strings.TrimSpace(claim))
	if claim == "text/html" || claim == "application/json" {
		return claim
	}
	text := strings.TrimLeftFunc(string(head), unicode.IsSpace)
	if strings.HasPrefix(text, "<svg") || strings.HasPrefix(text, "<?xml") || strings.Contains(text, "<svg") {
		return "image/svg+xml"
	}
	return claim
}

// pngSize reads the width and height of a PNG's IHDR. ok is false when
// fewer than 24 bytes are there.
func pngSize(head []byte) (width, height int64, ok bool) {
	if len(head) < 24 {
		return 0, 0, false
	}
	return int64(int32(binary.BigEndian.Uint32(head[16:20]))), int64(int32(binary.BigEndian.Uint32(head[20:24]))), true
}

// javaInt parses as Java's Integer.parseInt after trim().
func javaInt(s string) (int64, bool) {
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 32)
	return n, err == nil
}
