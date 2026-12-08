package npm

import (
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/contenthash"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
)

// nothingOf says that no row and no file of a version is here.
func nothingOf(t *testing.T, env *testkit.Env, name, version string) {
	t.Helper()
	versions, err := Versions(t.Context(), env.Pool, "npm", name)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range versions {
		if v.Version == version {
			t.Errorf("%s@%s has a row", name, version)
		}
	}
	pkg, _ := parsePackage(name)
	path, _ := tarballPath("npm", pkg, version)
	if _, err := os.Stat(filepath.Join(env.Data, filepath.FromSlash(path))); err == nil {
		t.Errorf("%s@%s has a file on the volume", name, version)
	}
	if _, err := env.Deps.Files.Get(t.Context(), path); !errors.Is(err, files.ErrNotFound) {
		t.Errorf("%s@%s has a stored_file row (%v)", name, version, err)
	}
	assertNoTemp(t, env)
}

// CopyVersion copies one version without a client read: the same rows and
// file as a copy on read.
func TestCopyVersion(t *testing.T) {
	java := newJava(t)
	const name = "@qits/backfill"
	first, second := doc(name, "1.0.0"), doc(name, "1.1.0")
	java.publish(first, ContentHashHeader, "v1:sha256:0a")
	java.publish(second)
	java.tag(name, "main", "1.0.0")
	env := start(t, java, nil)
	ctx := t.Context()
	who := upstream.Caller{Authorization: "Bearer " + env.Idp.System(t)}
	tarballGET := "GET " + Mount + "/npm/" + name + "/-/backfill-1.0.0.tgz"

	copied, n, err := CopyVersion(ctx, env.Deps, who, "npm", name, "1.0.0")
	if err != nil || !copied || n != int64(len(first.tarball)) {
		t.Fatalf("CopyVersion: %v %d %v, want true %d", copied, n, err, len(first.tarball))
	}
	if java.lastCred != who.Authorization {
		t.Errorf("the Java service got the credential %q", java.lastCred)
	}
	versions, err := Versions(ctx, env.Pool, "npm", name)
	if err != nil || len(versions) != 1 {
		t.Fatalf("the rows after the copy: %+v %v", versions, err)
	}
	v := versions[0]
	if v.Version != "1.0.0" || v.Source != files.SourceUpstream || v.Integrity != integrityOfBytes(first.tarball) || v.SizeBytes != int64(len(first.tarball)) {
		t.Errorf("the copied version: %+v", v)
	}
	stored, err := os.ReadFile(filepath.Join(env.Data, filepath.FromSlash(v.TarballPath)))
	if err != nil || string(stored) != string(first.tarball) {
		t.Errorf("the copied tarball: %d bytes, %v", len(stored), err)
	}
	// The Java tag that names the version came too; latest names 1.1.0 there.
	tags, _ := DistTags(ctx, env.Pool, "npm", name)
	if len(tags) != 1 || tags[0].Tag != "main" || tags[0].Version != "1.0.0" {
		t.Errorf("the dist-tags after the copy: %+v", tags)
	}
	if hash, found, err := contenthash.Lookup(ctx, env.Pool, "npm", contenthash.NPM, name, "1.0.0"); err != nil || !found || hash != "v1:sha256:0a" {
		t.Errorf("the content hash after the copy: %q %v %v", hash, found, err)
	}
	manifest, err := Manifest(ctx, env.Pool, "npm", name, "1.0.0")
	if err != nil || !strings.Contains(string(manifest), `"version":"1.0.0"`) {
		t.Errorf("the copied manifest: %s %v", manifest, err)
	}

	// The second call does nothing and fetches no tarball.
	if copied, n, err := CopyVersion(ctx, env.Deps, who, "npm", name, "1.0.0"); err != nil || copied || n != 0 {
		t.Errorf("CopyVersion again: %v %d %v, want false 0 nil", copied, n, err)
	}
	if got := java.count(tarballGET); got != 1 {
		t.Errorf("the tarball was fetched %d times, want 1", got)
	}
	// A read of the copied version is local.
	c := newClient(t, env)
	if res, body := c.get("/npm/" + name + "/-/backfill-1.0.0.tgz"); res.StatusCode != 200 || body != string(first.tarball) || res.Header.Get(upstream.Header) != "" {
		t.Errorf("a read after the copy: %d upstream=%q", res.StatusCode, res.Header.Get(upstream.Header))
	}

	// The Java service does not have it: the version, then the package.
	for _, missing := range [][2]string{{name, "9.9.9"}, {"no-such-package", "1.0.0"}} {
		copied, n, err := CopyVersion(ctx, env.Deps, who, "npm", missing[0], missing[1])
		if !errors.Is(err, upstream.ErrNotFound) || copied || n != 0 {
			t.Errorf("CopyVersion of %s@%s: %v %d %v, want ErrNotFound", missing[0], missing[1], copied, n, err)
		}
		nothingOf(t, env, missing[0], missing[1])
	}

	// A version deleted here stays deleted.
	if _, err := DeleteDistTag(ctx, env.Deps, "npm", name, "main"); err != nil {
		t.Fatal(err)
	}
	if err := Delete(ctx, env.Deps, "npm", name, "1.0.0"); err != nil {
		t.Fatal(err)
	}
	if copied, n, err := CopyVersion(ctx, env.Deps, who, "npm", name, "1.0.0"); err != nil || copied || n != 0 {
		t.Errorf("CopyVersion of a version deleted here: %v %d %v", copied, n, err)
	}
	nothingOf(t, env, name, "1.0.0")

	// The Java service is down: an error, and it is not "not found".
	java.status.Store(500)
	if copied, _, err := CopyVersion(ctx, env.Deps, who, "npm", name, "1.1.0"); err == nil || copied || errors.Is(err, upstream.ErrNotFound) || errors.Is(err, upstream.ErrOff) {
		t.Errorf("CopyVersion with the Java service down: %v %v", copied, err)
	}
	java.status.Store(0)
	nothingOf(t, env, name, "1.1.0")

	// A repository that is not an npm repository.
	if _, _, err := CopyVersion(ctx, env.Deps, who, "maven", name, "1.1.0"); err == nil {
		t.Error("CopyVersion into a maven repository passed")
	}
}

func TestCopyVersionUpstreamOff(t *testing.T) {
	env := start(t, nil, nil)
	copied, n, err := CopyVersion(t.Context(), env.Deps, upstream.Caller{}, "npm", "@qits/backfill", "1.0.0")
	if !errors.Is(err, upstream.ErrOff) || copied || n != 0 {
		t.Errorf("CopyVersion with the upstream off: %v %d %v, want ErrOff", copied, n, err)
	}
	// A version that is here needs no upstream.
	c := newClient(t, env)
	c.mustPublish(doc("local", "1.0.0"))
	if copied, n, err := CopyVersion(t.Context(), env.Deps, upstream.Caller{}, "npm", "local", "1.0.0"); err != nil || copied || n != 0 {
		t.Errorf("CopyVersion of a local version with the upstream off: %v %d %v", copied, n, err)
	}
}

// A broken tarball leaves nothing: no file, no temp file, no row.
func TestCopyVersionBrokenBody(t *testing.T) {
	java := newJava(t)
	java.publish(doc("short", "1.0.0"))
	liar := doc("liar", "1.0.0")
	java.publish(liar)
	env := start(t, java, nil)
	ctx := t.Context()
	who := upstream.Caller{Authorization: "Bearer " + env.Idp.System(t)}

	// The body ends before its declared length.
	java.shortTarballs.Store(true)
	copied, _, err := CopyVersion(ctx, env.Deps, who, "npm", "short", "1.0.0")
	if !errors.Is(err, upstream.ErrBroken) || copied {
		t.Errorf("CopyVersion of a short tarball: %v %v, want ErrBroken", copied, err)
	}
	nothingOf(t, env, "short", "1.0.0")
	java.shortTarballs.Store(false)

	// The tarball is whole, but it is not the one the packument names.
	real := httptest.NewRecorder()
	java.registry.ServeHTTP(real, httptest.NewRequest("GET", Mount+"/npm/liar", nil))
	packument := strings.Replace(real.Body.String(), integrityOfBytes(liar.tarball), "sha512-AAAA", 1)
	if packument == real.Body.String() {
		t.Fatal("the fixture's packument does not hold the integrity")
	}
	java.mu.Lock()
	java.canned[Mount+"/npm/liar"] = packument
	java.mu.Unlock()
	copied, n, err := CopyVersion(ctx, env.Deps, who, "npm", "liar", "1.0.0")
	if !errors.Is(err, upstream.ErrBroken) || copied || n != int64(len(liar.tarball)) {
		t.Errorf("CopyVersion of a tarball with another integrity: %v %d %v, want ErrBroken", copied, n, err)
	}
	nothingOf(t, env, "liar", "1.0.0")

	// Once the Java service answers well, the copy works.
	java.mu.Lock()
	delete(java.canned, Mount+"/npm/liar")
	java.mu.Unlock()
	if copied, _, err := CopyVersion(ctx, env.Deps, who, "npm", "liar", "1.0.0"); err != nil || !copied {
		t.Errorf("CopyVersion after the repair: %v %v", copied, err)
	}
}
