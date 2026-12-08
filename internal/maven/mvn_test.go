package maven_test

import (
	"archive/zip"
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/maven"
)

// The real client: mvn deploys a small jar and resolves it again, against
// the test service, with a CI run's bearer from a settings file (as the CI
// step does). Skipped when mvn is not on PATH. It needs the Maven plugins:
// from the local repository in QITS_TEST_MAVEN_REPO_LOCAL when that is set,
// else downloaded into a fresh one.
func TestTheRealMavenClient(t *testing.T) {
	mvn, err := exec.LookPath("mvn")
	if err != nil {
		t.Skip("mvn is not on PATH")
	}
	s := start(t, nil, nil)
	work := t.TempDir()

	var jar bytes.Buffer
	archive := zip.NewWriter(&jar)
	entry, _ := archive.Create("story.txt")
	_, _ = entry.Write([]byte("a small artifact\n"))
	_ = archive.Close()
	jarFile := filepath.Join(work, "story-library.jar")
	if err := os.WriteFile(jarFile, jar.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	settings := filepath.Join(work, "settings.xml")
	if err := os.WriteFile(settings, []byte(`<settings><servers><server><id>qits</id><configuration><httpHeaders><property>
<name>Authorization</name><value>Bearer `+s.ci+`</value></property></httpHeaders></configuration></server></servers></settings>`), 0o600); err != nil {
		t.Fatal(err)
	}
	local := os.Getenv("QITS_TEST_MAVEN_REPO_LOCAL")
	if local == "" {
		local = filepath.Join(work, "repository")
	}
	// A version of this run: never in a local repository already.
	version := "1.0." + time.Now().UTC().Format("20060102150405")
	repository := s.URL + "/artifacts/maven/maven"
	run := func(args ...string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, mvn, append([]string{"-B", "-ntp", "-s", settings, "-Dmaven.repo.local=" + local}, args...)...)
		cmd.Dir = work
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("mvn %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return string(out)
	}
	run("org.apache.maven.plugins:maven-deploy-plugin:3.1.4:deploy-file", "-DrepositoryId=qits", "-Durl="+repository,
		"-Dfile="+jarFile, "-DgroupId=eu.wohlben.qits.stories", "-DartifactId=story-library", "-Dversion="+version, "-Dpackaging=jar")

	base := "eu/wohlben/qits/stories/story-library/"
	res, body := s.get(base + version + "/story-library-" + version + ".jar")
	if res.StatusCode != 200 || body != jar.String() {
		t.Fatalf("the deployed jar: %d, %d bytes", res.StatusCode, len(body))
	}
	if res, body = s.get(base + "maven-metadata.xml"); res.StatusCode != 200 || !strings.Contains(body, "<release>"+version+"</release>") || !strings.Contains(body, "<version>"+version+"</version>") {
		t.Fatalf("metadata after the deploy: %d\n%s", res.StatusCode, body)
	}
	// Only the jar and the generated pom are stored: checksums and the
	// client's metadata are not.
	all, _ := maven.ListFiles(context.Background(), s.Pool, "maven")
	if len(all) != 2 {
		t.Errorf("stored files: %+v", all)
	}

	// Resolve it with a fresh look at the server: remove what the deploy
	// left in the local repository.
	_ = os.RemoveAll(filepath.Join(local, "eu", "wohlben", "qits", "stories", "story-library"))
	run("org.apache.maven.plugins:maven-dependency-plugin:3.8.1:get", "-Dartifact=eu.wohlben.qits.stories:story-library:"+version,
		"-DremoteRepositories=qits::default::"+repository)
	resolved, err := os.ReadFile(filepath.Join(local, "eu", "wohlben", "qits", "stories", "story-library", version, "story-library-"+version+".jar"))
	if err != nil || !bytes.Equal(resolved, jar.Bytes()) {
		t.Fatalf("the resolved jar: %v, %d bytes", err, len(resolved))
	}
	row, err := s.Deps.Files.Get(context.Background(), "maven/maven/"+base+version+"/story-library-"+version+".jar")
	if err != nil || !row.AccessedAt.Valid {
		t.Errorf("the resolve did not read the jar from the service: %v", err)
	}
}
