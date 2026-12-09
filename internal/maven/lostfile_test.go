package maven_test

import (
	"os"
	"path/filepath"
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/contenthash"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/maven"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

// A release pom whose file is gone while its row stays: the content-hash
// read no longer says "published", and a republish of the same bytes puts
// the file back (review S3).
func TestALostFileIsRepairedByARepublish(t *testing.T) {
	env := testkit.Start(t, testkit.Options{Families: []app.Family{repositories.Family(), maven.Family(), contenthash.Family()}})
	s := &service{Env: env, t: t, ci: env.Idp.CIRun(t), agent: env.Idp.Agent(t)}
	const p = "eu/wohlben/lib/1.0.0/lib-1.0.0.pom"
	body := pom("eu.wohlben", "lib", "1.0.0")
	hash := "X-Artifacts-Content-Hash: v1:sha256:" + digest("sha256", "src")
	if res, text := s.put(p, body, hash); res.StatusCode != 201 {
		t.Fatalf("publish: %d %s", res.StatusCode, text)
	}
	if err := os.Remove(filepath.Join(s.Data, "maven", "maven", filepath.FromSlash(p))); err != nil {
		t.Fatal(err)
	}
	if res, text := s.send("GET", "/artifacts/content-hashes/maven/eu.wohlben:lib/-/1.0.0", s.agent, nil); res.StatusCode != 404 {
		t.Errorf("the content-hash read of a version whose pom is gone: %d %s", res.StatusCode, text)
	}
	if res, text := s.put(p, body, hash); res.StatusCode != 201 {
		t.Fatalf("republish: %d %s", res.StatusCode, text)
	}
	if res, text := s.get(p); res.StatusCode != 200 || text != body {
		t.Errorf("the read after the republish: %d %q", res.StatusCode, text)
	}
	if res, _ := s.send("GET", "/artifacts/content-hashes/maven/eu.wohlben:lib/-/1.0.0", s.agent, nil); res.StatusCode != 200 {
		t.Errorf("the content-hash read after the republish: %d", res.StatusCode)
	}
}

// A delete whose unlink fails has removed the rows anyway: no row is left
// without its file. A file left behind has no row and is not served
// (review S4).
func TestADeleteNeverLeavesARowWithoutItsFile(t *testing.T) {
	s := start(t, nil, nil)
	a, b := "eu/wohlben/a/1.0.0/a-1.0.0.jar", "eu/wohlben/b/1.0.0/b-1.0.0.jar"
	s.mustPut(a, "jar a")
	s.mustPut(b, "jar b")
	dirA := filepath.Join(s.Data, "maven", "maven", "eu/wohlben/a/1.0.0")
	if err := os.Chmod(dirA, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dirA, 0o750)
	err := maven.DeleteFiles(t.Context(), s.Deps, "maven", []string{a, b}, nil)
	if err == nil {
		t.Log("the unlink of a was not refused (running as root?)")
	}
	for _, p := range []string{a, b} {
		_, there := s.onVolume(p)
		res, _ := s.get(p)
		if res.StatusCode != 404 {
			t.Errorf("%s after the delete: %d (on the volume: %v)", p, res.StatusCode, there)
		}
	}
	os.Chmod(dirA, 0o750)
	s.mustPut(a, "jar a")
	if res, text := s.get(a); res.StatusCode != 200 || text != "jar a" {
		t.Errorf("a after a new publish: %d %q", res.StatusCode, text)
	}
}
