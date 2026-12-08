package blobfs

import (
	"fmt"
	"strings"
)

const (
	maxSegmentBytes = 255
	maxPathBytes    = 4000
)

// Clean checks a relative slash path and returns it.
//
// It refuses, with ErrBadPath: an empty path; an absolute path; a backslash;
// a NUL or other control character; an empty segment ("a//b", a trailing
// slash); a "." or ".." segment; a first segment that starts with "."
// (reserved, for example ".tmp"); a segment longer than 255 bytes; a path
// longer than 4000 bytes.
//
// An accepted path is already in its normal form, so it is returned as is.
func Clean(rel string) (string, error) {
	if rel == "" {
		return "", badPath(rel, "empty")
	}
	if len(rel) > maxPathBytes {
		return "", badPath(rel[:64]+"...", "longer than 4000 bytes")
	}
	if rel[0] == '/' {
		return "", badPath(rel, "absolute")
	}
	for i := 0; i < len(rel); i++ {
		switch c := rel[i]; {
		case c == '\\':
			return "", badPath(rel, "backslash")
		case c < 0x20 || c == 0x7f:
			return "", badPath(rel, "control character")
		}
	}
	first := true
	for seg := range strings.SplitSeq(rel, "/") {
		switch {
		case seg == "":
			return "", badPath(rel, "empty segment")
		case seg == "." || seg == "..":
			return "", badPath(rel, "dot segment")
		case first && seg[0] == '.':
			return "", badPath(rel, "first segment starts with a dot")
		case len(seg) > maxSegmentBytes:
			return "", badPath(rel, "segment longer than 255 bytes")
		}
		first = false
	}
	return rel, nil
}

// Join builds a relative path from single segments and checks it with Clean.
// A segment that holds a "/" is ErrBadPath, so a name from a client cannot
// add levels. Use JoinPath for parts that may hold slashes.
func Join(segments ...string) (string, error) {
	for _, seg := range segments {
		if strings.Contains(seg, "/") {
			return "", badPath(seg, "slash in a segment")
		}
	}
	return JoinPath(segments...)
}

// JoinPath builds a relative path from parts that may themselves hold
// slashes ("org/example/lib") and checks the result with Clean. An empty
// part is ErrBadPath.
func JoinPath(parts ...string) (string, error) {
	for _, p := range parts {
		if p == "" {
			return "", badPath("", "empty part")
		}
	}
	return Clean(strings.Join(parts, "/"))
}

func badPath(rel, why string) error {
	return fmt.Errorf("%w: %q: %s", ErrBadPath, rel, why)
}
