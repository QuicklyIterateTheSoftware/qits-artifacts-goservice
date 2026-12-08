package gomod

import (
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/contenthash"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/ingress"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/server"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/health"
)

// secondProcess starts another instance of the service on the same volume
// and the same database, with its own gate, guard and file handles: the
// second process of a start-first deploy. It shares no memory with the first.
func secondProcess(t *testing.T, env *testkit.Env) string {
	t.Helper()
	volume, err := blobfs.Open(env.Data)
	if err != nil {
		t.Fatal(err)
	}
	validator := &auth.Validator{IdpURL: env.Idp.URL}
	own := &auth.ClientCredentials{TokenURL: env.Idp.URL + "/token", ClientID: testkit.OwnClientID, ClientSecret: testkit.OwnClientSecret}
	cfg, log := env.Deps.Config, env.Deps.Log
	d := &app.Deps{
		Config: cfg, DB: env.Pool, Volume: volume, Files: &files.Files{Volume: volume, DB: env.Pool},
		Auth: validator, Guard: &ingress.PublishGuard{Validator: validator, Log: log}, Log: log,
	}
	var probes health.Registry
	handler := ingress.Wrap(server.New(d, &probes, []app.Family{Family()}), ingress.Options{
		Gate:     &auth.Normalizer{Validator: validator, Client: own, IdpURL: env.Idp.URL, Domain: cfg.Domain, Log: log},
		Sessions: &auth.SessionGate{Client: own, IdpURL: env.Idp.URL, Domain: cfg.Domain, Log: log},
		CORS:     cfg.Ingress.CORS, Domain: cfg.Domain,
	})
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv.URL
}

// Two processes, one volume, one database: a .mod and a mismatched .zip of
// one version sent at the same moment end as exactly one 201 and one 400.
func TestTwoProcessesModAndMismatchedZip(t *testing.T) {
	f := start(t, testkit.Options{})
	urls := [2]string{f.env.URL, secondProcess(t, f.env)}
	m := prefix + "/both"
	const rounds = 24
	for i := range rounds {
		v := fmt.Sprintf("v1.0.%d", i)
		bodies := [2][]byte{goMod(m), moduleZip(m, v, "example.com/a v1.0.0")} // the zip's go.mod has one line more
		paths := [2]string{at(m, v) + ".mod", at(m, v) + ".zip"}
		var status [2]int
		var text [2]string
		var wg sync.WaitGroup
		gate := make(chan struct{})
		for k := range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-gate
				// Alternate which process gets which file.
				res, body := f.send("PUT", urls[(i+k)%2]+Mount+paths[k], f.ci, bodies[k])
				status[k], text[k] = res.StatusCode, body
			}()
		}
		close(gate)
		wg.Wait()
		created, refused := 0, 0
		for k := range 2 {
			switch {
			case status[k] == 201:
				created++
			case status[k] == 400 && text[k] == "the zip's go.mod differs from the published .mod":
				refused++
			}
		}
		if created != 1 || refused != 1 {
			t.Fatalf("round %d: .mod %d %q, .zip %d %q; want one 201 and one 400", i, status[0], text[0], status[1], text[1])
		}
		// The version is not visible, from either process.
		for _, url := range urls {
			if res, _ := f.send("GET", url+Mount+at(m, v)+".mod", f.agent, nil); res.StatusCode != 404 {
				t.Fatalf("round %d: the half version is visible: %d", i, res.StatusCode)
			}
		}
	}
}

// Two processes publish the same file at the same moment: the same bytes
// are two successes, other bytes are one 201 and one 403. And what one
// process published the other serves.
func TestTwoProcessesSameFile(t *testing.T) {
	f := start(t, testkit.Options{})
	urls := [2]string{f.env.URL, secondProcess(t, f.env)}
	m := prefix + "/same"
	both := func(path string, bodies [2][]byte) (status [2]int) {
		var wg sync.WaitGroup
		for k := range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				res, _ := f.send("PUT", urls[k]+Mount+path, f.ci, bodies[k])
				status[k] = res.StatusCode
			}()
		}
		wg.Wait()
		return status
	}
	for i := range 12 {
		v := fmt.Sprintf("v1.0.%d", i)
		if got := both(at(m, v)+".mod", [2][]byte{goMod(m), goMod(m)}); got != [2]int{201, 201} {
			t.Fatalf("round %d: the same .mod twice: %v", i, got)
		}
		zips := [2][]byte{moduleZip(m, v), zipOf(m, v, "go.mod", string(goMod(m)), "other.go", "package other\n")}
		got := both(at(m, v)+".zip", zips)
		if !(got == [2]int{201, 403} || got == [2]int{403, 201}) {
			t.Fatalf("round %d: two different zips: %v", i, got)
		}
		// Both processes serve the winner's bytes.
		winner := zips[0]
		if got[1] == 201 {
			winner = zips[1]
		}
		for _, url := range urls {
			if res, body := f.send("GET", url+Mount+at(m, v)+".zip", f.agent, nil); res.StatusCode != 200 || body != string(winner) {
				t.Fatalf("round %d: %s serves %d, %d bytes", i, url, res.StatusCode, len(body))
			}
		}
	}
	// The list is built from rows on each read: the second process sees all.
	if res, body := f.send("GET", urls[1]+Mount+"/go/"+m+"/@v/list", f.agent, nil); res.StatusCode != 200 || strings.Count(body, "\n") != 12 {
		t.Errorf("list from the second process: %d %q", res.StatusCode, body)
	}
}

// The Go API for the GC, the explorer and the content-hash reads.
func TestAPI(t *testing.T) {
	f := start(t, testkit.Options{})
	ctx := t.Context()
	a, b := prefix+"/a", prefix+"/B"
	f.publishVersion(a, "v1.0.0")
	f.publishVersion(a, "v1.1.0", b+" v0.20261204.81632", "example.com/outside v1.2.3 // indirect")
	_, zipped := f.publishVersion(b, "v0.20261204.81632")
	f.put(at(b, "v0.20261204.81632")+".info", []byte(`{"Version":"v0.20261204.81632"}`))
	f.put(at(b, "v0.20270101.1")+".mod", goMod(b)) // a half version
	f.put(at(b, "v0.20261204.81632")+".zip", zipped, contenthash.Header, "v1:sha256:"+"ab")
	f.get(at(a, "v1.0.0") + ".zip") // one read

	versions, err := ListVersions(ctx, f.env.Pool, "go")
	if err != nil || len(versions) != 4 {
		t.Fatalf("versions: %+v %v", versions, err)
	}
	names := ""
	for _, v := range versions {
		names += fmt.Sprintf("%s@%s:%d:%v ", v.Module, v.Version, len(v.Files), v.Published())
		for _, file := range v.Files {
			if file.SizeBytes <= 0 || len(file.SHA256) != 64 || file.StoredAt.IsZero() || file.CreatedAt.IsZero() || file.Source != files.SourcePublish {
				t.Errorf("file %+v", file)
			}
		}
		if v.StampedAt().IsZero() || v.LastAccessAt().Before(v.StampedAt()) || v.SizeBytes() <= 0 {
			t.Errorf("times and size of %s@%s", v.Module, v.Version)
		}
	}
	if want := b + "@v0.20261204.81632:3:true " + b + "@v0.20270101.1:1:false " + a + "@v1.0.0:2:true " + a + "@v1.1.0:2:true "; names != want {
		t.Errorf("versions: %q, want %q", names, want)
	}
	read := false
	for _, file := range versions[2].Files {
		read = read || file.Kind == KindZip && file.AccessedAt != nil
	}
	if !read {
		t.Error("the read of a zip left no access time")
	}

	modules, err := ListModules(ctx, f.env.Pool, "go")
	if err != nil || len(modules) != 2 || modules[0].Path != b || modules[0].Versions != 1 || modules[0].Files != 4 ||
		modules[1].Path != a || modules[1].Versions != 2 || modules[1].Files != 4 || modules[1].SizeBytes <= 0 || modules[1].NewestStoredAt.IsZero() {
		t.Errorf("modules: %+v %v", modules, err)
	}
	published, err := PublishedVersions(ctx, f.env.Pool, "go", a)
	if err != nil || len(published) != 2 || published[0].Text != "v1.0.0" || published[1].Text != "v1.1.0" {
		t.Errorf("published versions: %+v %v", published, err)
	}
	if hash, recorded, err := contenthash.Lookup(ctx, f.env.Pool, "go", "go", b, "v0.20261204.81632"); err != nil || !recorded || hash != "v1:sha256:ab" {
		t.Errorf("content hash: %q %v %v", hash, recorded, err)
	}

	// The requirements of a go.mod: the edges of the keep closure.
	reqs, err := Requirements(ctx, f.env.Deps, "go", a, "v1.1.0")
	if err != nil || len(reqs) != 2 || reqs[0] != (Coordinate{b, "v0.20261204.81632"}) || reqs[1] != (Coordinate{"example.com/outside", "v1.2.3"}) {
		t.Errorf("requirements: %+v %v", reqs, err)
	}
	if reqs, err := Requirements(ctx, f.env.Deps, "go", a, "v1.0.0"); err != nil || len(reqs) != 0 {
		t.Errorf("no requirements: %+v %v", reqs, err)
	}
	if _, err := Requirements(ctx, f.env.Deps, "go", a, "v9.9.9"); !errors.Is(err, ErrNoGoMod) {
		t.Errorf("requirements of an unknown version: %v", err)
	}

	// The repository list shows this family's figures: files, and bytes.
	res, body := f.env.Request(t, "GET", "/artifacts/api/repositories", f.agent, "")
	var total int64
	for _, v := range versions {
		total += v.SizeBytes()
	}
	// The same bytes stored twice (the go.mod of B) count once.
	if want := fmt.Sprintf(`"itemCount":8,"sizeBytes":%d`, total-int64(len(goMod(b)))); res.StatusCode != 200 || !strings.Contains(body, want) {
		t.Errorf("repository list: %d %s, want %s", res.StatusCode, body, want)
	}

	// Delete a version: files, rows and content hash go together.
	dir := filepath.Join(f.env.Data, "go", "go", prefix, "!b", "@v")
	if err := DeleteVersion(ctx, f.env.Deps, "go", b, "v0.20261204.81632"); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"mod", "zip", "info"} {
		if _, err := os.Stat(filepath.Join(dir, "v0.20261204.81632."+kind)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the .%s is still on the volume: %v", kind, err)
		}
	}
	if left, _ := ListVersions(ctx, f.env.Pool, "go"); len(left) != 3 {
		t.Errorf("after the delete: %+v", left)
	}
	if _, recorded, _ := contenthash.Lookup(ctx, f.env.Pool, "go", "go", b, "v0.20261204.81632"); recorded {
		t.Error("the content hash outlived its version")
	}
	var rows int
	if err := f.env.Pool.QueryRow(ctx, "select count(*) from stored_file where path like '%v0.20261204.81632%'").Scan(&rows); err != nil || rows != 0 {
		t.Errorf("stored_file rows after the delete: %d %v", rows, err)
	}
	if res, _ := f.get(at(b, "v0.20261204.81632") + ".mod"); res.StatusCode != 404 {
		t.Errorf("a deleted version answers %d", res.StatusCode)
	}
	if res, _ := f.get("/go/" + Escape(b) + "/@v/list"); res.StatusCode != 404 {
		t.Errorf("the list after the only version is deleted: %d", res.StatusCode)
	}
	if err := DeleteVersion(ctx, f.env.Deps, "go", b, "v0.20261204.81632"); !errors.Is(err, ErrNoSuchVersion) {
		t.Errorf("a second delete: %v", err)
	}
	// No tombstone: the version may be published again, with other bytes.
	if res, body := f.put(at(b, "v0.20261204.81632")+".mod", goMod(b, "example.com/x v1.0.0")); res.StatusCode != 201 {
		t.Errorf("a publish after the delete: %d %q", res.StatusCode, body)
	}
	// The half version goes too.
	if err := DeleteVersion(ctx, f.env.Deps, "go", b, "v0.20270101.1"); err != nil {
		t.Errorf("deleting a half version: %v", err)
	}
}
