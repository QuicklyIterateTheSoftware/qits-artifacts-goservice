package docs_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/docs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
)

// Copy is the backfill's way in: one version, without a client read.
func TestCopy(t *testing.T) {
	old := newJava(t)
	old.publish(t, "site", "1.0", map[string]string{"index.html": "<h1>old</h1>", "a.txt": "a"}, map[string]string{"git.branch.name": "main"}, javaTime)
	env := start(t, old, nil)
	now := time.Date(2026, 7, 1, 8, 0, 0, 0, time.UTC)
	env.Deps.Now = func() time.Time { return now }
	ctx := context.Background()
	who := upstream.Caller{Authorization: "Bearer " + env.Idp.System(t)}
	const index = "/artifacts/docs/docs/site/-/1.0/index.html"

	// The Java service does not have it.
	if copied, n, err := docs.Copy(ctx, env.Deps, who, "docs", "none", "1.0"); copied || n != 0 || !errors.Is(err, upstream.ErrNotFound) {
		t.Errorf("a version the Java service does not have: %v %d %v", copied, n, err)
	}
	// A broken description: no row.
	old.broken.Store("/artifacts/docs/docs/site/-/1.0")
	if copied, _, err := docs.Copy(ctx, env.Deps, who, "docs", "site", "1.0"); copied || !errors.Is(err, upstream.ErrBroken) {
		t.Errorf("a broken description: %v %v", copied, err)
	}
	if versions := mustVersions(t, env); len(versions) != 0 {
		t.Errorf("rows after a broken description: %v", versions)
	}
	// A broken file body: that file has no bytes, no stored_file row and no
	// temp file. The file before it (a.txt, in path order) is kept.
	old.broken.Store(index)
	copied, n, err := docs.Copy(ctx, env.Deps, who, "docs", "site", "1.0")
	if !errors.Is(err, upstream.ErrBroken) || n != 1 {
		t.Errorf("a broken file body: %v %d %v", copied, n, err)
	}
	if got := storedFiles(t, env, "site", "1.0"); got != 1 {
		t.Errorf("stored files after a broken body: %d", got)
	}
	if _, err := env.Deps.Files.Get(ctx, "docs/docs/site/-/1.0/index.html"); err == nil {
		t.Error("a broken body has a stored_file row")
	}
	if _, err := os.Stat(filepath.Join(env.Data, "docs", "docs", "site", "-", "1.0", "index.html")); !os.IsNotExist(err) {
		t.Errorf("a broken body is on the volume: %v", err)
	}
	if left := tempEntries(t, env); len(left) != 0 {
		t.Errorf("temp entries left: %v", left)
	}
	old.broken.Store("")

	// The next call copies the rest.
	copied, n, err = docs.Copy(ctx, env.Deps, who, "docs", "site", "1.0")
	if err != nil || !copied || n != int64(len("<h1>old</h1>")) {
		t.Fatalf("Copy: %v %d %v", copied, n, err)
	}
	v := mustVersions(t, env)["site@1.0"]
	if v.StoredFiles != 2 || v.Source != "upstream" || !v.PublishedAt.Equal(javaTime) || !v.StoredAt.Equal(now) || v.Meta["git.branch.name"] != "main" {
		t.Errorf("the copied version: %+v", v)
	}
	// The second call is a no-op and asks for no file.
	gets := old.gets.Load()
	if copied, n, err := docs.Copy(ctx, env.Deps, who, "docs", "site", "1.0"); copied || n != 0 || err != nil || old.gets.Load() != gets {
		t.Errorf("the second Copy: %v %d %v (asked %d times)", copied, n, err, old.gets.Load()-gets)
	}
	// A version published here is whole: nothing to copy, also with the Java service down.
	publish(t, env, "local", "1.0", site(t, map[string]string{"index.html": "here"}), nil)
	old.down.Store(true)
	if copied, n, err := docs.Copy(ctx, env.Deps, who, "docs", "local", "1.0"); copied || n != 0 || err != nil {
		t.Errorf("Copy of a local version: %v %d %v", copied, n, err)
	}
	// The Java service does not answer: an error, never "not found".
	if _, _, err := docs.Copy(ctx, env.Deps, who, "docs", "other", "1.0"); err == nil || errors.Is(err, upstream.ErrNotFound) || errors.Is(err, upstream.ErrOff) {
		t.Errorf("Copy with the Java service down: %v", err)
	}
}

func TestCopyWithTheUpstreamOff(t *testing.T) {
	env := start(t, nil, nil)
	ctx := context.Background()
	if copied, n, err := docs.Copy(ctx, env.Deps, upstream.Caller{}, "docs", "site", "1.0"); copied || n != 0 || !errors.Is(err, upstream.ErrOff) {
		t.Errorf("Copy with the upstream off: %v %d %v", copied, n, err)
	}
	publish(t, env, "local", "1.0", site(t, map[string]string{"index.html": "here"}), nil)
	if copied, n, err := docs.Copy(ctx, env.Deps, upstream.Caller{}, "docs", "local", "1.0"); copied || n != 0 || err != nil {
		t.Errorf("Copy of a local version with the upstream off: %v %d %v", copied, n, err)
	}
}

// The publish stamps come from the service clock, not from the database.
func TestPublishUsesTheServiceClock(t *testing.T) {
	env := start(t, nil, nil)
	now := time.Date(2020, 2, 3, 4, 5, 6, 0, time.UTC)
	env.Deps.Now = func() time.Time { return now }
	publish(t, env, "site", "1.0", site(t, map[string]string{"index.html": "x"}), nil)
	if v := mustVersions(t, env)["site@1.0"]; !v.PublishedAt.Equal(now) || !v.StoredAt.Equal(now) {
		t.Errorf("published at %v, stored at %v, want %v", v.PublishedAt, v.StoredAt, now)
	}
}
