package blobfs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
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
