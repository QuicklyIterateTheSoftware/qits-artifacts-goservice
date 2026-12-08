package blobfs

import (
	"errors"
	"strings"
	"testing"
)

func TestCleanAccepts(t *testing.T) {
	for _, rel := range []string{
		"a",
		"a/b",
		"maven/maven/org/example/lib/1.0/lib-1.0.jar",
		"npm/npm/@scope/name/-/name-1.0.0.tgz",
		"go/go/qits.wohlben.eu/x/@v/v0.20261208.1.zip",
		"docs/site/.hidden/index.html", // a dot is reserved in the first segment only
		"a/...",
		"a/b c/ü.txt",
		strings.Repeat("s", 255),
		strings.TrimSuffix(strings.Repeat("abcdefghi/", 400), "/"), // 3999 bytes
	} {
		got, err := Clean(rel)
		if err != nil {
			t.Errorf("Clean(%.40q) = %v, want nil", rel, err)
		}
		if got != rel {
			t.Errorf("Clean(%.40q) = %.40q, want it unchanged", rel, got)
		}
	}
}

func TestCleanRefuses(t *testing.T) {
	cases := map[string]string{
		"empty":                 "",
		"absolute":              "/a/b",
		"backslash":             `a\b`,
		"NUL":                   "a\x00b",
		"newline":               "a/b\n",
		"tab":                   "a\tb",
		"unit separator":        "a/\x1f",
		"DEL":                   "a\x7fb",
		"empty segment":         "a//b",
		"trailing slash":        "a/b/",
		"dot segment":           "a/./b",
		"dot only":              ".",
		"dotdot first":          "../a",
		"dotdot middle":         "a/../b",
		"dotdot last":           "a/..",
		"reserved tmp":          ".tmp/x",
		"reserved tmp alone":    ".tmp",
		"first segment dotfile": ".git/config",
		"long segment":          "a/" + strings.Repeat("s", 256),
		"long path":             strings.Repeat("abcdefghi/", 400) + "x", // 4001 bytes
	}
	for name, rel := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := Clean(rel)
			if !errors.Is(err, ErrBadPath) {
				t.Fatalf("Clean(%.40q) error = %v, want ErrBadPath", rel, err)
			}
			if got != "" {
				t.Fatalf("Clean(%.40q) = %q, want empty on error", rel, got)
			}
		})
	}
}

func TestCleanPathLengthEdge(t *testing.T) {
	exact := strings.Repeat("abcdefghi/", 399) + "abcdefghij" // 4000 bytes
	if len(exact) != 4000 {
		t.Fatalf("test path is %d bytes", len(exact))
	}
	if _, err := Clean(exact); err != nil {
		t.Fatalf("4000 bytes: %v", err)
	}
	if _, err := Clean(exact + "k"); !errors.Is(err, ErrBadPath) {
		t.Fatalf("4001 bytes: %v, want ErrBadPath", err)
	}
}

func TestJoin(t *testing.T) {
	good := []struct {
		segs []string
		want string
	}{
		{[]string{"maven", "maven", "org", "lib-1.0.jar"}, "maven/maven/org/lib-1.0.jar"},
		{[]string{"npm", "npm", "@scope", "name", "-", "name-1.0.0.tgz"}, "npm/npm/@scope/name/-/name-1.0.0.tgz"},
		{[]string{"one"}, "one"},
	}
	for _, c := range good {
		got, err := Join(c.segs...)
		if err != nil || got != c.want {
			t.Errorf("Join(%q) = %q, %v; want %q", c.segs, got, err, c.want)
		}
	}
	bad := [][]string{
		{},
		{""},
		{"a", ""},
		{"", "a"},
		{"a", "b/c"},
		{"a", "/b"},
		{"a", ".."},
		{"a", "."},
		{".tmp", "x"},
		{"a", `b\c`},
		{"a", "b\x00"},
		{"a", strings.Repeat("s", 256)},
	}
	for _, segs := range bad {
		if got, err := Join(segs...); !errors.Is(err, ErrBadPath) {
			t.Errorf("Join(%.40q) = %q, %v; want ErrBadPath", segs, got, err)
		}
	}
}

func TestJoinPath(t *testing.T) {
	got, err := JoinPath("maven/maven", "org/example/lib", "1.0", "lib-1.0.jar")
	if err != nil || got != "maven/maven/org/example/lib/1.0/lib-1.0.jar" {
		t.Fatalf("JoinPath = %q, %v", got, err)
	}
	for _, parts := range [][]string{
		{},
		{"a", ""},
		{"a", "b/../c"},
		{"a/", "b"},
		{"a", "/b"},
		{"/a", "b"},
		{".tmp/x"},
	} {
		if got, err := JoinPath(parts...); !errors.Is(err, ErrBadPath) {
			t.Errorf("JoinPath(%q) = %q, %v; want ErrBadPath", parts, got, err)
		}
	}
}
