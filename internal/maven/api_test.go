package maven_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/maven"
)

// The Go API for the GC, the explorer, the purge and the content-hash reads.
func TestListAndDelete(t *testing.T) {
	s := start(t, nil, nil)
	ctx := context.Background()
	hash := "v1:sha256:" + strings.Repeat("a", 64)
	for _, path := range []string{
		"eu/wohlben/qits/lib/1.0.0/lib-1.0.0.jar",
		"eu/wohlben/qits/lib/1.0.0/lib-1.0.0-sources.jar",
		"eu/wohlben/qits/lib/1.0.10/lib-1.0.10.pom",
		"eu/wohlben/qits/lib/1.0.9/lib-1.0.9.pom",
		"eu/wohlben/qits/lib/1.0.9/lib-1.0.9.jar", // a jar and no pom is not "the version exists"
		"eu/wohlben/qits/lib/2.0-SNAPSHOT/lib-2.0-SNAPSHOT.pom",
		"eu/wohlben/qits/lib/2.0-SNAPSHOT/lib-2.0-20260802.123456-1.jar",
		"eu/wohlben/qits/lib/x/other/1.0/other-1.0.pom", // a deeper group that shares the prefix
		"eu/wohlben/qits/lib-extra/1.0/lib-extra-1.0.pom",
	} {
		s.mustPut(path, "bytes of "+path)
	}
	if res, body := s.put("eu/wohlben/qits/lib/1.0.0/lib-1.0.0.pom", "the pom", "X-Artifacts-Content-Hash: "+hash); res.StatusCode != 201 {
		t.Fatal(res.StatusCode, body)
	}
	s.get("eu/wohlben/qits/lib/1.0.0/lib-1.0.0.jar")

	all, err := maven.ListFiles(ctx, s.Pool, "maven")
	if err != nil || len(all) != 10 || !slices.IsSortedFunc(all, func(a, b maven.File) int { return strings.Compare(a.Path, b.Path) }) {
		t.Fatalf("ListFiles: %d %v", len(all), err)
	}
	var jar maven.File
	for _, f := range all {
		if f.Name == "lib-1.0.0.jar" {
			jar = f
		}
	}
	if !jar.Parsed || jar.GroupID != "eu.wohlben.qits" || jar.ArtifactID != "lib" || jar.Version != "1.0.0" ||
		jar.Path != "eu/wohlben/qits/lib/1.0.0/lib-1.0.0.jar" || jar.VolumePath != "maven/maven/"+jar.Path || jar.Repository != "maven" ||
		jar.SizeBytes != int64(len("bytes of "+jar.Path)) || jar.SHA256 != digest("sha256", "bytes of "+jar.Path) ||
		jar.StoredAt.IsZero() || jar.AccessedAt == nil || jar.Source != "publish" {
		t.Errorf("a file: %+v", jar)
	}
	if all[len(all)-1].AccessedAt != nil {
		t.Error("a file nobody read has no access time")
	}

	// One artifact, by its exact coordinates.
	lib, err := maven.ListArtifactFiles(ctx, s.Pool, "maven", "eu.wohlben.qits", "lib")
	if err != nil || len(lib) != 8 {
		t.Fatalf("ListArtifactFiles: %d %v", len(lib), err)
	}
	versions, err := maven.ReleaseVersions(ctx, s.Pool, "maven", "eu.wohlben.qits", "lib")
	if err != nil || !slices.Equal(versions, []string{"1.0.0", "1.0.9", "1.0.10"}) {
		t.Errorf("ReleaseVersions: %v %v", versions, err)
	}
	f, err := maven.Open(ctx, s.Deps, "maven", "eu/wohlben/qits/lib/1.0.0/lib-1.0.0.pom")
	if err != nil {
		t.Fatal(err)
	}
	if raw, _ := io.ReadAll(f); string(raw) != "the pom" {
		t.Errorf("Open: %q", raw)
	}
	f.Close()

	// A delete of several files is all or nothing.
	err = maven.DeleteFiles(ctx, s.Deps, "maven", []string{"eu/wohlben/qits/lib/1.0.9/lib-1.0.9.pom", "eu/wohlben/qits/lib/1.0.9/lib-1.0.9.war"}, nil)
	if !errors.Is(err, maven.ErrMoved) || err.Error() != "no such maven path eu/wohlben/qits/lib/1.0.9/lib-1.0.9.war to collect — the store moved since the plan was computed: "+maven.ErrMoved.Error() {
		t.Fatalf("a path that is not there: %v", err)
	}
	if res, _ := s.get("eu/wohlben/qits/lib/1.0.9/lib-1.0.9.pom"); res.StatusCode != 200 {
		t.Fatal("a refused delete removed a file")
	}
	// One timestamped set of a snapshot: its files go, the rest stays.
	if err := maven.DeleteFiles(ctx, s.Deps, "maven", []string{"eu/wohlben/qits/lib/2.0-SNAPSHOT/lib-2.0-20260802.123456-1.jar"}, nil); err != nil {
		t.Fatal(err)
	}
	if res, _ := s.get("eu/wohlben/qits/lib/2.0-SNAPSHOT/lib-2.0-SNAPSHOT.pom"); res.StatusCode != 200 {
		t.Error("the literal snapshot file went with the timestamped set")
	}

	// A version goes whole: rows, files, the directory, the content hash.
	removed, err := maven.DeleteVersion(ctx, s.Deps, "maven", "eu.wohlben.qits", "lib", "1.0.0")
	if err != nil || !slices.Equal(removed, []string{
		"eu/wohlben/qits/lib/1.0.0/lib-1.0.0-sources.jar", "eu/wohlben/qits/lib/1.0.0/lib-1.0.0.jar", "eu/wohlben/qits/lib/1.0.0/lib-1.0.0.pom",
	}) {
		t.Fatalf("DeleteVersion: %v %v", removed, err)
	}
	for _, path := range removed {
		if res, _ := s.get(path); res.StatusCode != 404 {
			t.Errorf("%s is still served: %d", path, res.StatusCode)
		}
	}
	if _, err := os.Stat(filepath.Join(s.Data, "maven/maven/eu/wohlben/qits/lib/1.0.0")); !os.IsNotExist(err) {
		t.Errorf("the version directory was left: %v", err)
	}
	if _, found, _ := maven.ContentHash(ctx, s.Pool, "maven", "eu.wohlben.qits:lib", "1.0.0"); found {
		t.Error("the content hash was left")
	}
	// The derived document follows at once; nothing is stored for it.
	if _, body := s.get("eu/wohlben/qits/lib/maven-metadata.xml"); strings.Contains(body, "<version>1.0.0</version>") || !strings.Contains(body, "<version>1.0.9</version>") {
		t.Errorf("metadata after the delete:\n%s", body)
	}
	// No tombstone: the version may be deployed again, with other bytes.
	s.mustPut("eu/wohlben/qits/lib/1.0.0/lib-1.0.0.jar", "a fresh deploy")
	// A version with no file: nothing to delete, no error.
	if removed, err := maven.DeleteVersion(ctx, s.Deps, "maven", "eu.wohlben.qits", "lib", "9.9.9"); err != nil || len(removed) != 0 {
		t.Errorf("an absent version: %v %v", removed, err)
	}
	// A path that could leave the repository is refused, not followed.
	if err := maven.DeleteFiles(ctx, s.Deps, "maven", []string{"../../x"}, nil); !errors.Is(err, maven.ErrMoved) {
		t.Errorf("a traversal: %v", err)
	}
	s.tempIsEmpty()
}
