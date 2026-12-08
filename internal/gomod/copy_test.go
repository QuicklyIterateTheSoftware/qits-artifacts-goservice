package gomod

import (
	"errors"
	"os"
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/contenthash"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
)

// nothingStored says that the go tree holds no visible version and no file.
func nothingStored(t *testing.T, f *fixture) {
	t.Helper()
	versions, err := ListVersions(t.Context(), f.env.Pool, "go")
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range versions {
		if v.Published() || len(v.Files) != 0 {
			t.Errorf("rows are left: %+v", v)
		}
	}
	if n, _, err := f.env.Deps.Volume.TreeSize("go"); err != nil && !errors.Is(err, os.ErrNotExist) || n != 0 {
		t.Errorf("%d files are left (%v)", n, err)
	}
	if tmp, _ := os.ReadDir(f.env.Data + "/.tmp"); len(tmp) != 0 {
		t.Errorf("temp files are left: %v", tmp)
	}
}

// CopyVersion copies one version without a client read: the same rows and
// files as a copy on read, plus the content hash.
func TestCopyVersion(t *testing.T) {
	java := newFakeJava()
	f := start(t, testkit.Options{Java: java})
	ctx := t.Context()
	who := upstream.Caller{Authorization: "Bearer " + f.env.Idp.System(t)}
	m := prefix + "/Backfill/lib"
	old := oldVersion(m, "v0.20261128.112701")
	old.hash = "v1:sha256:" + "0ddba11"
	java.add(old)
	withInfo := oldVersion(m, "v0.20261129.1")
	withInfo.info = []byte(`{"Version":"v0.20261129.1","Time":"2026-11-29T00:00:01Z","Origin":{"VCS":"git"}}`)
	java.add(withInfo)

	copied, n, err := CopyVersion(ctx, f.env.Deps, who, "go", m, old.version)
	want := int64(len(old.mod) + len(old.zip) + len(old.derived()))
	if err != nil || !copied || n != want {
		t.Fatalf("CopyVersion: %v %d %v, want true %d", copied, n, err, want)
	}
	if java.bearer != who.Authorization {
		t.Errorf("the Java service got the credential %q", java.bearer)
	}
	versions, err := ListVersions(ctx, f.env.Pool, "go")
	if err != nil || len(versions) != 1 || len(versions[0].Files) != 2 || !versions[0].Published() {
		t.Fatalf("rows after the copy: %+v %v", versions, err)
	}
	for _, file := range versions[0].Files {
		if file.Source != files.SourceUpstream {
			t.Errorf("the copied .%s has source %q", file.Kind, file.Source)
		}
		if file.Kind == KindZip && file.CreatedAt.UTC().Format("2006-01-02T15:04:05Z") != old.time {
			t.Errorf("the copied zip's time: %s", file.CreatedAt)
		}
	}
	if hash, found, err := contenthash.Lookup(ctx, f.env.Pool, "go", contenthash.Go, m, old.version); err != nil || !found || hash != old.hash {
		t.Errorf("the content hash after the copy: %q %v %v", hash, found, err)
	}

	// The second call does nothing and asks the Java service nothing.
	asked := java.total()
	if copied, n, err := CopyVersion(ctx, f.env.Deps, who, "go", m, old.version); err != nil || copied || n != 0 {
		t.Errorf("CopyVersion again: %v %d %v, want false 0 nil", copied, n, err)
	}
	if java.total() != asked {
		t.Errorf("the second call asked the Java service %d times", java.total()-asked)
	}
	// The reads are local and give the Java bytes.
	for kind, body := range map[string][]byte{"info": old.derived(), "mod": old.mod, "zip": old.zip} {
		res, got := f.get(at(m, old.version) + "." + kind)
		if res.StatusCode != 200 || got != string(body) || res.Header.Get(upstream.Header) != "" {
			t.Errorf("the local .%s: %d, %d bytes, upstream %q", kind, res.StatusCode, len(got), res.Header.Get(upstream.Header))
		}
	}

	// A version with a published .info: three files. Java has no hash for it.
	copied, n, err = CopyVersion(ctx, f.env.Deps, who, "go", m, withInfo.version)
	if err != nil || !copied || n != int64(len(withInfo.mod)+len(withInfo.zip)+len(withInfo.info)) {
		t.Errorf("CopyVersion of a version with an .info: %v %d %v", copied, n, err)
	}
	if res, got := f.get(at(m, withInfo.version) + ".info"); res.StatusCode != 200 || got != string(withInfo.info) {
		t.Errorf("the copied .info: %d %q", res.StatusCode, got)
	}
	if _, found, _ := contenthash.Lookup(ctx, f.env.Pool, "go", contenthash.Go, m, withInfo.version); found {
		t.Error("a hash was recorded for a version that has none in the Java ledger")
	}

	// The Java service does not have it.
	copied, n, err = CopyVersion(ctx, f.env.Deps, who, "go", m, "v9.9.9")
	if !errors.Is(err, upstream.ErrNotFound) || copied || n != 0 {
		t.Errorf("CopyVersion of an absent version: %v %d %v, want ErrNotFound", copied, n, err)
	}
	// Names that are no module version, and a repository of another type.
	for _, bad := range [][3]string{{"go", m, "latest"}, {"go", "no dots", "v1.0.0"}, {"npm", m, "v1.0.0"}} {
		if copied, _, err := CopyVersion(ctx, f.env.Deps, who, bad[0], bad[1], bad[2]); err == nil || copied {
			t.Errorf("CopyVersion(%v) passed", bad)
		}
	}
	// The Java service is down: an error, and it is not "not found".
	java.mu.Lock()
	java.down = 500
	java.mu.Unlock()
	if copied, _, err := CopyVersion(ctx, f.env.Deps, who, "go", m, "v1.2.3"); err == nil || copied || errors.Is(err, upstream.ErrNotFound) {
		t.Errorf("CopyVersion with the Java service down: %v %v", copied, err)
	}
}

func TestCopyVersionUpstreamOff(t *testing.T) {
	f := start(t, testkit.Options{})
	m := prefix + "/backfill"
	copied, n, err := CopyVersion(t.Context(), f.env.Deps, upstream.Caller{}, "go", m, "v1.0.0")
	if !errors.Is(err, upstream.ErrOff) || copied || n != 0 {
		t.Errorf("CopyVersion with the upstream off: %v %d %v, want ErrOff", copied, n, err)
	}
	// A version that is here needs no upstream.
	f.publishVersion(m, "v1.0.0")
	if copied, n, err := CopyVersion(t.Context(), f.env.Deps, upstream.Caller{}, "go", m, "v1.0.0"); err != nil || copied || n != 0 {
		t.Errorf("CopyVersion of a local version with the upstream off: %v %d %v", copied, n, err)
	}
}

// A broken body leaves nothing: no file, no temp file, no visible version.
func TestCopyVersionBrokenBody(t *testing.T) {
	java := newFakeJava()
	f := start(t, testkit.Options{Java: java})
	ctx := t.Context()
	who := upstream.Caller{Authorization: "Bearer " + f.env.Idp.System(t)}
	m := prefix + "/broken"
	old := oldVersion(m, "v1.0.0")
	java.add(old)
	zipPath := Mount + at(m, "v1.0.0") + ".zip"

	// The zip ends before its declared length.
	java.set(zipPath, javaDoc{body: old.zip[:len(old.zip)/2], contentType: "application/zip", short: true})
	copied, _, err := CopyVersion(ctx, f.env.Deps, who, "go", m, "v1.0.0")
	if !errors.Is(err, upstream.ErrBroken) || copied {
		t.Errorf("CopyVersion of a short zip: %v %v, want ErrBroken", copied, err)
	}
	nothingStored(t, f)

	// A whole body that is not the version's zip.
	java.set(zipPath, javaDoc{body: []byte("no zip"), contentType: "application/zip"})
	copied, _, err = CopyVersion(ctx, f.env.Deps, who, "go", m, "v1.0.0")
	if !errors.Is(err, upstream.ErrBroken) || copied {
		t.Errorf("CopyVersion of a zip that is no zip: %v %v, want ErrBroken", copied, err)
	}
	nothingStored(t, f)

	// Once the Java service answers well, the copy works.
	java.add(old)
	if copied, _, err := CopyVersion(ctx, f.env.Deps, who, "go", m, "v1.0.0"); err != nil || !copied {
		t.Errorf("CopyVersion after the repair: %v %v", copied, err)
	}
}
