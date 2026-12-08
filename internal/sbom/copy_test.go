package sbom

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
)

// Copy is the backfill's way in: one document, without a client read.
func TestCopy(t *testing.T) {
	old := &java{}
	env := start(t, old, nil)
	ctx := t.Context()
	who := upstream.Caller{Authorization: "Bearer " + env.Idp.System(t)}
	stored := func() int {
		all, _ := List(ctx, env.Pool, Repository)
		return len(all)
	}

	// The Java service does not have it.
	if copied, n, err := Copy(ctx, env.Deps, who, "npm", "@s/n", "9.9"); copied || n != 0 || !errors.Is(err, upstream.ErrNotFound) {
		t.Errorf("a document the Java service does not have: %v %d %v", copied, n, err)
	}
	// The Java service is down: an error, never "not found".
	old.mode.Store("down")
	if copied, _, err := Copy(ctx, env.Deps, who, "npm", "@s/n", "1.0"); copied || err == nil || errors.Is(err, upstream.ErrNotFound) || errors.Is(err, upstream.ErrOff) {
		t.Errorf("Copy with the Java service down: %v %v", copied, err)
	}
	// A broken body, and a document the listing does not name: nothing stored.
	for _, mode := range []string{"short", "unlisted"} {
		old.mode.Store(mode)
		if copied, _, err := Copy(ctx, env.Deps, who, "npm", "@s/n", "1.0"); copied || !errors.Is(err, upstream.ErrBroken) {
			t.Errorf("mode %s: %v %v", mode, copied, err)
		}
	}
	path, _ := Path("npm", "@s/n", "1.0")
	if _, err := os.Stat(filepath.Join(env.Data, filepath.FromSlash(path))); !os.IsNotExist(err) {
		t.Errorf("a broken body is on the volume: %v", err)
	}
	if _, err := env.Deps.Files.Get(ctx, path); err == nil || stored() != 0 {
		t.Errorf("rows after a broken body: %v, %d documents", err, stored())
	}
	if left, _ := os.ReadDir(filepath.Join(env.Data, ".tmp")); len(left) != 0 {
		t.Errorf("temp files left: %v", left)
	}
	old.mode.Store("")

	// Copy, with the creation time and spec version of the Java service.
	copied, n, err := Copy(ctx, env.Deps, who, "npm", "@s/n", "1.0")
	if err != nil || !copied || n != int64(len(javaDocs["1.0"])) {
		t.Fatalf("Copy: %v %d %v", copied, n, err)
	}
	e, ok, _ := Find(ctx, env.Pool, "npm", "@s/n", "1.0")
	want, _ := time.Parse(time.RFC3339Nano, javaCreated["1.0"])
	if !ok || e.Source != "upstream" || e.SpecVersion != "1.5" || !e.CreatedAt.Equal(want) || e.SHA256 != sha(javaDocs["1.0"]) {
		t.Errorf("the copied row: %+v", e)
	}
	if onDisk, err := os.ReadFile(filepath.Join(env.Data, filepath.FromSlash(e.Path))); err != nil || string(onDisk) != javaDocs["1.0"] {
		t.Errorf("the copied file: %q %v", onDisk, err)
	}
	// The second call is a no-op and does not ask the Java service.
	gets, lists := old.gets.Load(), old.lists.Load()
	if copied, n, err := Copy(ctx, env.Deps, who, "npm", "@s/n", "1.0"); copied || n != 0 || err != nil || old.gets.Load() != gets || old.lists.Load() != lists {
		t.Errorf("the second Copy: %v %d %v", copied, n, err)
	}
	// A read after the copy is local.
	if res, out := send(t, env, "GET", Mount+"/npm/@s/n/-/1.0", env.Idp.Agent(t), nil, false); res.StatusCode != 200 || out != javaDocs["1.0"] || old.gets.Load() != gets {
		t.Errorf("a read after Copy: %d %q", res.StatusCode, out)
	}
}

func TestCopyWithTheUpstreamOff(t *testing.T) {
	env := start(t, nil, nil)
	if copied, n, err := Copy(t.Context(), env.Deps, upstream.Caller{}, "npm", "@s/n", "1.0"); copied || n != 0 || !errors.Is(err, upstream.ErrOff) {
		t.Errorf("Copy with the upstream off: %v %d %v", copied, n, err)
	}
	// A document that is here needs no upstream.
	if res, out := send(t, env, "PUT", Mount+"/npm/@s/n/-/1.0", env.Idp.CIRun(t), []byte(bom("1.6", "mine")), false); res.StatusCode != 201 {
		t.Fatalf("publish: %d %s", res.StatusCode, out)
	}
	if copied, n, err := Copy(t.Context(), env.Deps, upstream.Caller{}, "npm", "@s/n", "1.0"); copied || n != 0 || err != nil {
		t.Errorf("Copy of a local document with the upstream off: %v %d %v", copied, n, err)
	}
}

// The creation stamp comes from the service clock, not from the database.
func TestPublishUsesTheServiceClock(t *testing.T) {
	env := start(t, nil, nil)
	now := time.Date(2020, 2, 3, 4, 5, 6, 0, time.UTC)
	env.Deps.Now = func() time.Time { return now }
	res, out := send(t, env, "PUT", Mount+"/npm/n/-/1.0", env.Idp.CIRun(t), []byte(bom("1.6", "x")), false)
	e, _, _ := Find(t.Context(), env.Pool, "npm", "n", "1.0")
	if res.StatusCode != 201 || !e.CreatedAt.Equal(now) {
		t.Errorf("publish: %d %s, created at %v, want %v", res.StatusCode, out, e.CreatedAt, now)
	}
	send(t, env, "GET", Mount+"/npm/n/-/1.0", env.Idp.Agent(t), nil, false)
	if e, _, _ := Find(t.Context(), env.Pool, "npm", "n", "1.0"); e.AccessedAt == nil || !e.AccessedAt.Equal(now) {
		t.Errorf("accessed at %v, want %v", e.AccessedAt, now)
	}
}
