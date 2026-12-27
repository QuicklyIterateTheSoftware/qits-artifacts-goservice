package blobfs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestTempTree(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	tree, err := s.StageTree()
	if err != nil {
		t.Fatal(err)
	}
	info, err := tree.Write(ctx, "a/b/index.html", strings.NewReader("hello"), WriteOptions{})
	if err != nil || info.Size != 5 || info.Sums[SHA256] == "" {
		t.Fatalf("write: %+v %v", info, err)
	}
	if _, err := tree.Write(ctx, "a/b/index.html", strings.NewReader("again"), WriteOptions{}); !errors.Is(err, ErrExists) {
		t.Errorf("the same path twice: %v", err)
	}
	if _, err := tree.Write(ctx, "a/b/index.html/x", strings.NewReader("x"), WriteOptions{}); !errors.Is(err, ErrBadPath) {
		t.Errorf("a file below a file: %v", err)
	}
	if _, err := tree.Write(ctx, "a/b", strings.NewReader("x"), WriteOptions{}); !errors.Is(err, ErrBadPath) {
		t.Errorf("a file on a directory: %v", err)
	}
	if _, err := tree.Write(ctx, ".nojekyll", strings.NewReader(""), WriteOptions{}); err != nil {
		t.Errorf("a dot file inside the tree: %v", err)
	}
	for _, bad := range []string{"../x", "/x", "a/../../x", "a//b", ""} {
		if _, err := tree.Write(ctx, bad, strings.NewReader("x"), WriteOptions{}); !errors.Is(err, ErrBadPath) {
			t.Errorf("%q: %v", bad, err)
		}
	}
	if _, err := tree.Write(ctx, "big", strings.NewReader("123456"), WriteOptions{MaxBytes: 5}); err == nil {
		t.Error("a file over the cap was written")
	}
	// Nothing is visible before the commit.
	if ok, _ := s.Exists("docs/site/1.0/a/b/index.html"); ok {
		t.Fatal("visible before the commit")
	}
	if err := tree.Commit("docs/site/1.0"); err != nil {
		t.Fatal(err)
	}
	f, got, err := s.OpenFile("docs/site/1.0/a/b/index.html")
	if err != nil || got.Size != 5 {
		t.Fatalf("after the commit: %+v %v", got, err)
	}
	f.Close()
	if _, err := os.Stat(filepath.Join(s.Root(), "docs/site/1.0/big")); !os.IsNotExist(err) {
		t.Errorf("the refused file is in the tree: %v", err)
	}
	tree.Discard() // nothing to do after a commit
	if ok, _ := s.Exists("docs/site/1.0/a/b/index.html"); !ok {
		t.Fatal("Discard after Commit removed the tree")
	}

	// The first tree at a path wins.
	second, _ := s.StageTree()
	if _, err := second.Write(ctx, "other.html", strings.NewReader("x"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := second.Commit("docs/site/1.0"); !errors.Is(err, ErrExists) {
		t.Errorf("a second tree at the same path: %v", err)
	}
	second.Discard()
	left, _ := os.ReadDir(filepath.Join(s.Root(), tmpDir))
	if len(left) != 0 {
		t.Errorf("temp entries left: %v", left)
	}
}

func TestTempTreeLink(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, rel := range []string{"blobs/aa/one", "blobs/bb/two"} {
		if _, err := s.Write(ctx, rel, strings.NewReader("bytes of "+rel), CreateOnly, WriteOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	tree, err := s.StageTree()
	if err != nil {
		t.Fatal(err)
	}
	defer tree.Discard()
	for _, rel := range []string{"a/one", "a/again", ".nojekyll"} {
		if err := tree.Link(ctx, "blobs/aa/one", rel); err != nil {
			t.Fatalf("%s: %v", rel, err)
		}
	}
	ended, cancel := context.WithCancel(ctx)
	cancel()
	for _, c := range []struct {
		name, from, rel string
		ctx             context.Context
		want            error
	}{
		{"the same path twice", "blobs/bb/two", "a/one", ctx, ErrExists},
		{"a file below a file", "blobs/bb/two", "a/one/x", ctx, ErrBadPath},
		{"a file far below a file", "blobs/bb/two", "a/one/x/y", ctx, ErrBadPath},
		{"a file on a directory", "blobs/bb/two", "a", ctx, ErrBadPath},
		{"a path out of the tree", "blobs/bb/two", "../x", ctx, ErrBadPath},
		{"a source out of the volume", "../x", "x", ctx, ErrBadPath},
		{"no source", "blobs/cc/three", "x", ctx, ErrNotFound},
		{"an ended request", "blobs/bb/two", "x", ended, context.Canceled},
	} {
		if err := tree.Link(c.ctx, c.from, c.rel); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", c.name, err, c.want)
		}
	}

	// Past the file system's cap of links the bytes are copied.
	tree.link = func(from, to string) error { return &os.LinkError{Op: "link", Old: from, New: to, Err: syscall.EMLINK} }
	if err := tree.Link(ctx, "blobs/bb/two", "copied"); err != nil {
		t.Fatal(err)
	}
	if err := tree.Link(ctx, "blobs/cc/three", "gone"); !errors.Is(err, ErrNotFound) {
		t.Errorf("a source that went before the copy: %v", err)
	}
	// A failure that is not about the source is no ErrNotFound.
	tree.link = func(from, to string) error { return os.ErrNotExist }
	if err := tree.Link(ctx, "blobs/bb/two", "x"); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("a missing target directory: %v", err)
	}

	if err := tree.Commit("docs/site/1.0"); err != nil {
		t.Fatal(err)
	}
	if err := tree.Link(ctx, "blobs/bb/two", "late"); !errors.Is(err, errTempDone) {
		t.Errorf("after the commit: %v", err)
	}
	stat := func(rel string) os.FileInfo {
		t.Helper()
		st, err := os.Stat(filepath.Join(s.Root(), rel))
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	if one := stat("blobs/aa/one"); !os.SameFile(one, stat("docs/site/1.0/a/one")) || !os.SameFile(one, stat("docs/site/1.0/a/again")) {
		t.Error("a linked file is not the source's inode")
	}
	if os.SameFile(stat("blobs/bb/two"), stat("docs/site/1.0/copied")) {
		t.Error("the copy is a link")
	}
	// Each name lives on without the other.
	if err := s.Delete("blobs/aa/one"); err != nil {
		t.Fatal(err)
	}
	for rel, want := range map[string]string{"a/one": "bytes of blobs/aa/one", "copied": "bytes of blobs/bb/two"} {
		if raw, err := os.ReadFile(filepath.Join(s.Root(), "docs/site/1.0", rel)); err != nil || string(raw) != want {
			t.Errorf("%s: %q %v", rel, raw, err)
		}
	}
}
