package daemons

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
)

// Copy is the backfill's way in: one version, without a client read.
func TestCopy(t *testing.T) {
	old := &java{}
	env := start(t, old, nil)
	ctx := t.Context()
	who := upstream.Caller{Authorization: "Bearer " + env.Idp.System(t)}
	stored := func() bool {
		ok, _ := Has(ctx, env.Pool, Repository, "old", "1.0")
		return ok
	}

	// The Java service does not have it.
	if copied, n, err := Copy(ctx, env.Deps, who, "none", "1.0"); copied || n != 0 || !errors.Is(err, upstream.ErrNotFound) {
		t.Errorf("a version the Java service does not have: %v %d %v", copied, n, err)
	}
	// Not a name of this wire: refused before anything is asked.
	if _, _, err := Copy(ctx, env.Deps, who, "../x", "1.0"); err == nil {
		t.Error("a bad name was accepted")
	}
	// The Java service is down: an error, never "not found".
	old.mode.Store("down")
	if copied, _, err := Copy(ctx, env.Deps, who, "old", "1.0"); copied || err == nil || errors.Is(err, upstream.ErrNotFound) || errors.Is(err, upstream.ErrOff) {
		t.Errorf("Copy with the Java service down: %v %v", copied, err)
	}
	// A broken body leaves nothing.
	old.mode.Store("short")
	if copied, _, err := Copy(ctx, env.Deps, who, "old", "1.0"); copied || !errors.Is(err, upstream.ErrBroken) {
		t.Errorf("a broken body: %v %v", copied, err)
	}
	old.mode.Store("")
	// Without the publish time nothing is stored.
	old.explorer.Store(403)
	if copied, n, err := Copy(ctx, env.Deps, who, "old", "1.0"); copied || n != int64(len(javaBinary)) || err == nil {
		t.Errorf("Copy without the publish time: %v %d %v", copied, n, err)
	}
	old.explorer.Store(0)
	if stored() {
		t.Fatal("a failed Copy stored a row")
	}
	if _, err := env.Deps.Files.Get(ctx, "daemons/daemons/old/1.0"); err == nil {
		t.Error("a failed Copy left a stored_file row")
	}
	if _, err := os.Stat(filepath.Join(env.Data, "daemons", "daemons", "old", "1.0")); !os.IsNotExist(err) {
		t.Errorf("a failed Copy left a file: %v", err)
	}
	if left, _ := os.ReadDir(filepath.Join(env.Data, ".tmp")); len(left) != 0 {
		t.Errorf("temp files left: %v", left)
	}

	// Copy, with the publish time of the Java service.
	copied, n, err := Copy(ctx, env.Deps, who, "old", "1.0")
	if err != nil || !copied || n != int64(len(javaBinary)) {
		t.Fatalf("Copy: %v %d %v", copied, n, err)
	}
	e, ok, _ := Find(ctx, env.Pool, Repository, "old", "1.0")
	want, _ := time.Parse(time.RFC3339Nano, javaPublishedAt)
	if !ok || e.Source != "upstream" || e.SHA256 != sha(javaBinary) || !e.PublishedAt.Equal(want) {
		t.Errorf("the copied row: %+v", e)
	}
	if onDisk, err := os.ReadFile(filepath.Join(env.Data, filepath.FromSlash(e.Path))); err != nil || string(onDisk) != javaBinary {
		t.Errorf("the copied file: %q %v", onDisk, err)
	}
	// The second call is a no-op and does not ask the Java service.
	gets, lists := old.gets.Load(), old.lists.Load()
	if copied, n, err := Copy(ctx, env.Deps, who, "old", "1.0"); copied || n != 0 || err != nil || old.gets.Load() != gets || old.lists.Load() != lists {
		t.Errorf("the second Copy: %v %d %v", copied, n, err)
	}
	// A read after the copy is local.
	if res, out := send(t, env, "GET", Mount+"/old/1.0", env.Idp.Agent(t), nil, false); res.StatusCode != 200 || out != javaBinary || old.gets.Load() != gets {
		t.Errorf("a read after Copy: %d %q", res.StatusCode, out)
	}
}

func TestCopyWithTheUpstreamOff(t *testing.T) {
	env := start(t, nil, nil)
	if copied, n, err := Copy(t.Context(), env.Deps, upstream.Caller{}, "old", "1.0"); copied || n != 0 || !errors.Is(err, upstream.ErrOff) {
		t.Errorf("Copy with the upstream off: %v %d %v", copied, n, err)
	}
	if res, out := send(t, env, "PUT", Mount+"/old/1.0", env.Idp.CIRun(t), []byte("mine"), false); res.StatusCode != 201 {
		t.Fatalf("publish: %d %s", res.StatusCode, out)
	}
	if copied, n, err := Copy(t.Context(), env.Deps, upstream.Caller{}, "old", "1.0"); copied || n != 0 || err != nil {
		t.Errorf("Copy of a local version with the upstream off: %v %d %v", copied, n, err)
	}
}

// The publish stamp comes from the service clock, not from the database.
func TestPublishUsesTheServiceClock(t *testing.T) {
	env := start(t, nil, nil)
	now := time.Date(2020, 2, 3, 4, 5, 6, 0, time.UTC)
	env.Deps.Now = func() time.Time { return now }
	res, out := send(t, env, "PUT", Mount+"/d/1.0", env.Idp.CIRun(t), []byte("x"), false)
	e, _, _ := Find(t.Context(), env.Pool, Repository, "d", "1.0")
	if res.StatusCode != 201 || !e.PublishedAt.Equal(now) {
		t.Errorf("publish: %d %s, published at %v, want %v", res.StatusCode, out, e.PublishedAt, now)
	}
	send(t, env, "GET", Mount+"/d/1.0", env.Idp.Agent(t), nil, false)
	if e, _, _ := Find(t.Context(), env.Pool, Repository, "d", "1.0"); e.AccessedAt == nil || !e.AccessedAt.Equal(now) {
		t.Errorf("accessed at %v, want %v", e.AccessedAt, now)
	}
}

// The listings with the upstream on: what is here and what the Java service
// lists, each once, in the Java order.
func TestListingsWithUpstream(t *testing.T) {
	down := false
	status := 0
	old := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down {
			http.Error(w, "boom", 500)
			return
		}
		if status != 0 {
			w.WriteHeader(status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/artifacts/api/repositories/daemons/daemons":
			_, _ = io.WriteString(w, `{"daemons":[`+
				`{"name":"both","versionCount":2,"latestVersion":"2.0","latestPublishedAt":"2026-02-01T00:00:00Z","sizeBytes":7},`+
				`{"name":"there","versionCount":1,"latestVersion":"1.0","latestPublishedAt":"2026-01-01T00:00:00Z","sizeBytes":3}]}`)
		case "/artifacts/api/repositories/daemons/daemons/both/versions":
			// 3.0 is here too (a copy): the local row wins.
			_, _ = io.WriteString(w, `{"versions":[`+
				`{"version":"3.0","digest":"sha256:ffff","sizeBytes":1,"publishedAt":"2026-03-01T00:00:00Z","accessedAt":null},`+
				`{"version":"2.0","digest":"sha256:abcd","sizeBytes":4,"publishedAt":"2026-02-01T00:00:00Z","accessedAt":"2026-02-02T00:00:00Z"},`+
				`{"version":"1.0","digest":"sha256:0123","sizeBytes":3,"publishedAt":"2026-01-01T00:00:00.5Z","accessedAt":null}]}`)
		case "/artifacts/api/repositories/daemons/daemons/unknown/versions":
			_, _ = io.WriteString(w, `{"versions":[]}`)
		default:
			http.NotFound(w, r)
		}
	})
	env := start(t, old, nil)
	ctx := t.Context()
	who := upstream.Caller{Authorization: "Bearer " + env.Idp.Agent(t)}
	// Here: "both" 3.0 (March) and 1.5 (mid January), and "here" 1.0.
	for _, p := range []struct {
		name, version string
		at            time.Time
	}{
		{"both", "3.0", time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)},
		{"both", "1.5", time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)},
		{"here", "1.0", time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)},
	} {
		env.Deps.Now = func() time.Time { return p.at }
		if res, out := send(t, env, "PUT", Mount+"/"+p.name+"/"+p.version, env.Idp.CIRun(t), []byte(p.name+p.version), false); res.StatusCode != 201 {
			t.Fatalf("publish: %d %s", res.StatusCode, out)
		}
	}

	names, err := NamesWithUpstream(ctx, env.Deps, who, Repository)
	if err != nil || !reflect.DeepEqual(names, []string{"both", "here", "there"}) {
		t.Errorf("the names: %v %v", names, err)
	}
	versions, err := VersionsWithUpstream(ctx, env.Deps, who, Repository, "both")
	var got []string
	for _, e := range versions {
		got = append(got, e.Version+" "+e.Source)
	}
	if err != nil || !reflect.DeepEqual(got, []string{"3.0 publish", "2.0 upstream", "1.5 publish", "1.0 upstream"}) {
		t.Fatalf("the versions: %v %v", got, err)
	}
	if e := versions[0]; e.SHA256 != sha("both3.0") || e.Path == "" {
		t.Errorf("a version in both stores is not the local row: %+v", e)
	}
	accessed := time.Date(2026, 2, 2, 0, 0, 0, 0, time.UTC)
	if e := versions[1]; e.SHA256 != "abcd" || e.SizeBytes != 4 || e.Path != "" || e.Name != "both" || e.Repository != Repository ||
		!e.PublishedAt.Equal(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)) || e.AccessedAt == nil || !e.AccessedAt.Equal(accessed) {
		t.Errorf("a version only the Java service holds: %+v", e)
	}
	// A daemon only here, one only there, one nowhere.
	for name, want := range map[string]int{"here": 1, "unknown": 0} {
		if list, err := VersionsWithUpstream(ctx, env.Deps, who, Repository, name); err != nil || len(list) != want {
			t.Errorf("the versions of %s: %v %v", name, list, err)
		}
	}
	// The listings store nothing.
	if all, _ := List(ctx, env.Pool, Repository); len(all) != 3 {
		t.Errorf("a listing stored something: %+v", all)
	}

	// The Java service does not answer: its error, and no list.
	down = true
	if names, err := NamesWithUpstream(ctx, env.Deps, who, Repository); err == nil || names != nil || errors.Is(err, upstream.ErrNotFound) {
		t.Errorf("the names with the Java service down: %v %v", names, err)
	}
	if list, err := VersionsWithUpstream(ctx, env.Deps, who, Repository, "here"); err == nil || list != nil || errors.Is(err, upstream.ErrNotFound) {
		t.Errorf("the versions with the Java service down: %v %v", list, err)
	}
	// It refuses the credential: an error too.
	down, status = false, 403
	var refused *upstream.StatusError
	if _, err := NamesWithUpstream(ctx, env.Deps, who, Repository); !errors.As(err, &refused) || refused.Status != 403 {
		t.Errorf("the names with a refused credential: %v", err)
	}
	// The local-only functions still answer.
	if names, err := Names(ctx, env.Pool, Repository); err != nil || !reflect.DeepEqual(names, []string{"both", "here"}) {
		t.Errorf("Names: %v %v", names, err)
	}
}

// With the upstream off the listings are the local ones.
func TestListingsWithTheUpstreamOff(t *testing.T) {
	env := start(t, nil, nil)
	if res, out := send(t, env, "PUT", Mount+"/d/1.0", env.Idp.CIRun(t), []byte("x"), false); res.StatusCode != 201 {
		t.Fatalf("publish: %d %s", res.StatusCode, out)
	}
	names, err := NamesWithUpstream(t.Context(), env.Deps, upstream.Caller{}, Repository)
	if err != nil || !reflect.DeepEqual(names, []string{"d"}) {
		t.Errorf("the names: %v %v", names, err)
	}
	if list, err := VersionsWithUpstream(t.Context(), env.Deps, upstream.Caller{}, Repository, "d"); err != nil || len(list) != 1 {
		t.Errorf("the versions: %v %v", list, err)
	}
}
