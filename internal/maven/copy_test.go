package maven_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/contenthash"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/maven"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
)

func (s *service) caller() upstream.Caller {
	return upstream.Service()
}

// Copy brings one file over without a client read. A release pom brings
// its content hash. The second call does nothing.
func TestCopy(t *testing.T) {
	java := newJava()
	ctx := context.Background()
	thePom := "eu/wohlben/qits/old/1.0.0/old-1.0.0.pom"
	theJar := "eu/wohlben/qits/old/1.0.0/old-1.0.0.jar"
	hash := "v1:sha256:" + strings.Repeat("a", 64)
	java.files[thePom], java.files[theJar] = "the pom", "the jar bytes"
	java.hashes["eu.wohlben.qits:old@1.0.0"] = hash
	s := start(t, java, nil)

	copied, size, err := maven.Copy(ctx, s.Deps, s.caller(), "maven", thePom)
	if !copied || size != int64(len("the pom")) || err != nil {
		t.Fatalf("the first copy: %v %d %v", copied, size, err)
	}
	if !java.credentials["Bearer "+s.Idp.Own(t)] || java.credentials["Bearer "+s.agent] {
		t.Error("the Java service did not get the service's own bearer, or got the caller's")
	}
	if got, ok := s.onVolume(thePom); !ok || got != "the pom" {
		t.Errorf("on the volume: %q %v", got, ok)
	}
	all, _ := maven.ListFiles(ctx, s.Pool, "maven")
	if len(all) != 1 || all[0].Source != "upstream" || all[0].GroupID != "eu.wohlben.qits" || all[0].ArtifactID != "old" || all[0].Version != "1.0.0" {
		t.Errorf("the copied row: %+v", all)
	}
	if value, found, _ := maven.ContentHash(ctx, s.Pool, "maven", "eu.wohlben.qits:old", "1.0.0"); !found || value != hash {
		t.Errorf("the content hash was not copied: %q %v", value, found)
	}

	copied, size, err = maven.Copy(ctx, s.Deps, s.caller(), "maven", thePom)
	if copied || size != 0 || err != nil {
		t.Errorf("the second copy: %v %d %v", copied, size, err)
	}
	if java.count("GET", thePom) != 1 || java.count("GET", "content-hash eu.wohlben.qits:old@1.0.0") != 1 {
		t.Errorf("the Java service was asked again: file %d, hash %d", java.count("GET", thePom), java.count("GET", "content-hash eu.wohlben.qits:old@1.0.0"))
	}
	// The copy is a plain local file for a client.
	if res, body := s.get(thePom); res.StatusCode != 200 || body != "the pom" || res.Header.Get("X-Qits-Upstream") != "" {
		t.Errorf("the read after the copy: %d %q", res.StatusCode, body)
	}

	// A jar has no content hash: the ledger is not asked.
	copied, size, err = maven.Copy(ctx, s.Deps, s.caller(), "maven", theJar)
	if !copied || size != int64(len("the jar bytes")) || err != nil {
		t.Errorf("the jar: %v %d %v", copied, size, err)
	}
	if java.count("GET", "content-hash eu.wohlben.qits:old@1.0.0") != 1 {
		t.Error("a jar asked for a content hash")
	}
	s.tempIsEmpty()
}

// The Java service has no such file: upstream.ErrNotFound, nothing stored.
func TestCopyOfAFileJavaDoesNotHave(t *testing.T) {
	s := start(t, newJava(), nil)
	copied, size, err := maven.Copy(context.Background(), s.Deps, s.caller(), "maven", "eu/wohlben/qits/none/1.0.0/none-1.0.0.pom")
	if copied || size != 0 || !errors.Is(err, upstream.ErrNotFound) {
		t.Errorf("got %v %d %v", copied, size, err)
	}
	if all, _ := maven.ListFiles(context.Background(), s.Pool, "maven"); len(all) != 0 {
		t.Errorf("something was stored: %+v", all)
	}
	s.tempIsEmpty()
}

// No Java service: upstream.ErrOff. A file stored here is still a no-op.
func TestCopyWithTheUpstreamOff(t *testing.T) {
	s := start(t, nil, nil)
	ctx := context.Background()
	copied, size, err := maven.Copy(ctx, s.Deps, s.caller(), "maven", "g/a/1.0/a-1.0.pom")
	if copied || size != 0 || !errors.Is(err, upstream.ErrOff) {
		t.Errorf("got %v %d %v", copied, size, err)
	}
	s.mustPut("g/a/1.0/a-1.0.pom", "pom")
	if copied, size, err := maven.Copy(ctx, s.Deps, s.caller(), "maven", "g/a/1.0/a-1.0.pom"); copied || size != 0 || err != nil {
		t.Errorf("stored here: %v %d %v", copied, size, err)
	}
}

// A body that ends early is upstream.ErrBroken and leaves nothing. The next
// call copies the file.
func TestCopyOfABrokenBodyLeavesNothing(t *testing.T) {
	java := newJava()
	ctx := context.Background()
	path := "eu/wohlben/qits/broken/1.0.0/broken-1.0.0.jar"
	java.files[path] = strings.Repeat("0123456789", 5000)
	java.short = true
	s := start(t, java, nil)

	copied, size, err := maven.Copy(ctx, s.Deps, s.caller(), "maven", path)
	if copied || size != 0 || !errors.Is(err, upstream.ErrBroken) {
		t.Fatalf("got %v %d %v", copied, size, err)
	}
	if all, _ := maven.ListFiles(ctx, s.Pool, "maven"); len(all) != 0 {
		t.Fatalf("a broken body was stored: %+v", all)
	}
	if _, ok := s.onVolume(path); ok {
		t.Fatal("a broken body is on the volume")
	}
	s.tempIsEmpty()

	java.set(func() { java.short = false })
	if copied, size, err := maven.Copy(ctx, s.Deps, s.caller(), "maven", path); !copied || size != 50000 || err != nil {
		t.Errorf("the next copy: %v %d %v", copied, size, err)
	}
}

// Checksums and maven-metadata.xml are derived: nothing to copy, and the
// Java service is not asked. A repository that does not exist is an error.
func TestCopyRefusesWhatIsNotAStoredFile(t *testing.T) {
	java := newJava()
	java.files["g/a/1.0/a-1.0.jar"] = "jar"
	s := start(t, java, nil)
	ctx := context.Background()
	for _, path := range []string{"g/a/1.0/a-1.0.jar.sha1", "g/a/1.0/a-1.0.jar.md5", "g/a/maven-metadata.xml", "g/a/maven-metadata.xml.sha256"} {
		if copied, _, err := maven.Copy(ctx, s.Deps, s.caller(), "maven", path); copied || !errors.Is(err, maven.ErrDerived) {
			t.Errorf("%s: %v %v", path, copied, err)
		}
		if java.count("GET", path) != 0 {
			t.Errorf("%s: the Java service was asked", path)
		}
	}
	if copied, _, err := maven.Copy(ctx, s.Deps, s.caller(), "nowhere", "g/a/1.0/a-1.0.jar"); copied || !errors.Is(err, repositories.ErrNotFound) {
		t.Errorf("an unknown repository: %v %v", copied, err)
	}
	if copied, _, err := maven.Copy(ctx, s.Deps, s.caller(), "maven", "g/../a-1.0.jar"); copied || err == nil {
		t.Errorf("an unsafe path: %v %v", copied, err)
	}
	if all, _ := maven.ListFiles(ctx, s.Pool, "maven"); len(all) != 0 {
		t.Errorf("something was stored: %+v", all)
	}
}

// The Java ledger cannot answer: the pom is stored, the error says the hash
// is missing, and the next call copies only the hash.
func TestCopyTriesTheContentHashAgain(t *testing.T) {
	java := newJava()
	ctx := context.Background()
	thePom := "eu/wohlben/qits/late/1.0.0/late-1.0.0.pom"
	hash := "v1:sha256:" + strings.Repeat("b", 64)
	java.files[thePom] = "the pom"
	java.hashes["eu.wohlben.qits:late@1.0.0"] = hash
	java.hashFail = 500
	s := start(t, java, nil)

	copied, size, err := maven.Copy(ctx, s.Deps, s.caller(), "maven", thePom)
	var status *upstream.StatusError
	if !copied || size != 7 || !errors.As(err, &status) {
		t.Fatalf("got %v %d %v", copied, size, err)
	}
	if _, ok := s.onVolume(thePom); !ok {
		t.Error("the pom is not stored")
	}
	java.set(func() { java.hashFail = 0 })
	if copied, size, err := maven.Copy(ctx, s.Deps, s.caller(), "maven", thePom); copied || size != 0 || err != nil {
		t.Errorf("the next call: %v %d %v", copied, size, err)
	}
	if value, _, _ := maven.ContentHash(ctx, s.Pool, "maven", "eu.wohlben.qits:late", "1.0.0"); value != hash {
		t.Errorf("the content hash: %q", value)
	}
	if java.count("GET", thePom) != 1 {
		t.Errorf("the file was fetched %d times", java.count("GET", thePom))
	}
}

// A release pom read by a client brings its content hash too: the GET path
// and Copy share one implementation.
func TestCopyOnReadBringsTheContentHash(t *testing.T) {
	java := newJava()
	thePom := "eu/wohlben/qits/read/1.0.0/read-1.0.0.pom"
	hash := "v1:sha256:" + strings.Repeat("c", 64)
	java.files[thePom] = "the pom"
	java.hashes["eu.wohlben.qits:read@1.0.0"] = hash
	s := start(t, java, nil)
	if res, body := s.get(thePom); res.StatusCode != 200 || body != "the pom" {
		t.Fatalf("the read: %d %q", res.StatusCode, body)
	}
	s.waitForRow(thePom)
	for range 300 {
		if value, _, _ := maven.ContentHash(context.Background(), s.Pool, "maven", "eu.wohlben.qits:read", "1.0.0"); value == hash {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Error("the content hash was not copied")
}

// The content-hash reads ask this family which versions exist: release
// versions whose pom is stored, in Maven's order.
func TestContentHashReadsKnowTheVersions(t *testing.T) {
	env := testkit.Start(t, testkit.Options{Families: []app.Family{repositories.Family(), maven.Family(), contenthash.Family()}})
	s := &service{Env: env, t: t, ci: env.Idp.CIRun(t), agent: env.Idp.Agent(t)}
	hash := "v1:sha256:" + strings.Repeat("d", 64)
	if res, body := s.put("g/a/1.9.0/a-1.9.0.pom", "pom", "X-Artifacts-Content-Hash: "+hash); res.StatusCode != 201 {
		t.Fatalf("%d %s", res.StatusCode, body)
	}
	s.mustPut("g/a/1.10.0/a-1.10.0.pom", "pom")
	s.mustPut("g/a/2.0.0/a-2.0.0.jar", "a jar without a pom")
	s.mustPut("g/a/3.0-SNAPSHOT/a-3.0-SNAPSHOT.pom", "pom")
	for path, want := range map[string]string{
		"/artifacts/content-hashes/maven/g:a/-/newest": `{"ecosystem":"maven","name":"g:a","version":"1.10.0","contentHash":null}`,
		"/artifacts/content-hashes/maven/g:a/-/1.9.0":  `{"ecosystem":"maven","name":"g:a","version":"1.9.0","contentHash":"` + hash + `"}`,
	} {
		if res, body := s.send("GET", path, s.agent, nil); res.StatusCode != 200 || body != want {
			t.Errorf("%s: %d %s", path, res.StatusCode, body)
		}
	}
	for _, version := range []string{"2.0.0", "3.0-SNAPSHOT"} {
		if res, body := s.send("GET", "/artifacts/content-hashes/maven/g:a/-/"+version, s.agent, nil); res.StatusCode != 404 {
			t.Errorf("%s: %d %s", version, res.StatusCode, body)
		}
	}
}
