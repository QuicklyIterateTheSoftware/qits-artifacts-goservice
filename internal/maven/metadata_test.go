package maven

import (
	"errors"
	"testing"
	"time"
)

var updated = time.Date(2026, 8, 2, 12, 45, 1, 999, time.FixedZone("x", 7200))

// The exact text of the Java service (MavenMetadata.artifactDocument).
func TestArtifactDocument(t *testing.T) {
	got := artifactDocument("eu.wohlben.qits", "lib", artifactListing{Versions: []string{"1.0.10", "1.0.1-SNAPSHOT", "1.0.0", "1.0.9", "2.0-SNAPSHOT"}, LastUpdated: updated})
	want := `<?xml version="1.0" encoding="UTF-8"?>
<metadata>
  <groupId>eu.wohlben.qits</groupId>
  <artifactId>lib</artifactId>
  <versioning>
    <latest>2.0-SNAPSHOT</latest>
    <release>1.0.10</release>
    <versions>
      <version>1.0.0</version>
      <version>1.0.1-SNAPSHOT</version>
      <version>1.0.9</version>
      <version>1.0.10</version>
      <version>2.0-SNAPSHOT</version>
    </versions>
    <lastUpdated>20260802104501</lastUpdated>
  </versioning>
</metadata>
`
	if got != want {
		t.Fatalf("got:\n%s", got)
	}
}

// Only snapshots: no <release> line. Values are escaped, quotes are not.
func TestArtifactDocumentWithoutARelease(t *testing.T) {
	got := artifactDocument("a&b", `x<"y">`, artifactListing{Versions: []string{"1.0-SNAPSHOT"}, LastUpdated: updated})
	want := `<?xml version="1.0" encoding="UTF-8"?>
<metadata>
  <groupId>a&amp;b</groupId>
  <artifactId>x&lt;"y"&gt;</artifactId>
  <versioning>
    <latest>1.0-SNAPSHOT</latest>
    <versions>
      <version>1.0-SNAPSHOT</version>
    </versions>
    <lastUpdated>20260802104501</lastUpdated>
  </versioning>
</metadata>
`
	if got != want {
		t.Fatalf("got:\n%s", got)
	}
}

// The exact text of the Java service (MavenMetadata.snapshotDocument).
func TestSnapshotDocument(t *testing.T) {
	got := snapshotDocument("eu.wohlben.qits", "lib", "1.0.1-SNAPSHOT", snapshotListing{LastUpdated: updated, Files: []SnapshotFile{
		{Extension: "jar", Classifier: "sources", Timestamp: "20260802.124501", BuildNumber: 4},
		{Extension: "pom", Timestamp: "20260802.124501", BuildNumber: 4},
		{Extension: "jar", Timestamp: "20260802.124501", BuildNumber: 4},
		{Extension: "jar", Timestamp: "20260802.123456", BuildNumber: 10},
		{Extension: "jar", Timestamp: "20260802.123456", BuildNumber: 9},
	}})
	want := `<?xml version="1.0" encoding="UTF-8"?>
<metadata>
  <groupId>eu.wohlben.qits</groupId>
  <artifactId>lib</artifactId>
  <version>1.0.1-SNAPSHOT</version>
  <versioning>
    <snapshot>
      <timestamp>20260802.124501</timestamp>
      <buildNumber>4</buildNumber>
    </snapshot>
    <lastUpdated>20260802104501</lastUpdated>
    <snapshotVersions>
      <snapshotVersion>
        <extension>jar</extension>
        <value>1.0.1-20260802.123456-9</value>
        <updated>20260802123456</updated>
      </snapshotVersion>
      <snapshotVersion>
        <extension>jar</extension>
        <value>1.0.1-20260802.123456-10</value>
        <updated>20260802123456</updated>
      </snapshotVersion>
      <snapshotVersion>
        <extension>jar</extension>
        <value>1.0.1-20260802.124501-4</value>
        <updated>20260802124501</updated>
      </snapshotVersion>
      <snapshotVersion>
        <classifier>sources</classifier>
        <extension>jar</extension>
        <value>1.0.1-20260802.124501-4</value>
        <updated>20260802124501</updated>
      </snapshotVersion>
      <snapshotVersion>
        <extension>pom</extension>
        <value>1.0.1-20260802.124501-4</value>
        <updated>20260802124501</updated>
      </snapshotVersion>
    </snapshotVersions>
  </versioning>
</metadata>
`
	if got != want {
		t.Fatalf("got:\n%s", got)
	}
}

// The merge of the migration: the result lists both stores, and rendering
// what was read from a Java document gives that document back.
func TestMergeArtifact(t *testing.T) {
	older := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	java := artifactDocument("g", "a&b", artifactListing{Versions: []string{"1.0.0", "1.0.1-SNAPSHOT", "weird<1>"}, LastUpdated: updated})

	// Nothing local: the Java document comes back byte for byte.
	merged, err := mergeArtifact(artifactListing{}, []byte(java))
	if err != nil || artifactDocument("g", "a&b", merged) != java {
		t.Fatalf("round trip: %v\n%s", err, artifactDocument("g", "a&b", merged))
	}
	// Local versions are added once; the newer lastUpdated wins.
	merged, err = mergeArtifact(artifactListing{Versions: []string{"2.0.0", "1.0.0"}, LastUpdated: older}, []byte(java))
	if err != nil {
		t.Fatal(err)
	}
	want := artifactDocument("g", "a&b", artifactListing{Versions: []string{"1.0.0", "1.0.1-SNAPSHOT", "weird<1>", "2.0.0"}, LastUpdated: updated})
	if got := artifactDocument("g", "a&b", merged); got != want {
		t.Fatalf("got:\n%s", got)
	}
	newer := updated.Add(time.Hour)
	merged, _ = mergeArtifact(artifactListing{Versions: []string{"2.0.0"}, LastUpdated: newer}, []byte(java))
	if !merged.LastUpdated.Equal(newer) {
		t.Errorf("lastUpdated went back: %v", merged.LastUpdated)
	}
	for _, broken := range []string{"", "not xml", "<metadata><versioning><versions><version>1</version></versions></versioning></metadata>", "<html>"} {
		if _, err := mergeArtifact(artifactListing{}, []byte(broken)); !errors.Is(err, errNotMetadata) {
			t.Errorf("%q: %v", broken, err)
		}
	}
}

func TestMergeSnapshot(t *testing.T) {
	javaFiles := []SnapshotFile{
		{Extension: "jar", Timestamp: "20260802.123456", BuildNumber: 3},
		{Extension: "jar", Classifier: "sources", Timestamp: "20260802.123456", BuildNumber: 3},
		{Extension: "pom", Timestamp: "20260802.123456", BuildNumber: 3},
	}
	java := snapshotDocument("g", "a", "1.0.1-SNAPSHOT", snapshotListing{Files: javaFiles, LastUpdated: updated})
	merged, err := mergeSnapshot(snapshotListing{}, "1.0.1-SNAPSHOT", []byte(java))
	if err != nil || snapshotDocument("g", "a", "1.0.1-SNAPSHOT", merged) != java {
		t.Fatalf("round trip: %v", err)
	}
	local := []SnapshotFile{
		{Extension: "jar", Timestamp: "20260803.010203", BuildNumber: 4},
		{Extension: "pom", Timestamp: "20260802.123456", BuildNumber: 3}, // in both stores
	}
	newer := updated.Add(24 * time.Hour)
	merged, err = mergeSnapshot(snapshotListing{Files: local, LastUpdated: newer}, "1.0.1-SNAPSHOT", []byte(java))
	if err != nil {
		t.Fatal(err)
	}
	want := snapshotDocument("g", "a", "1.0.1-SNAPSHOT", snapshotListing{Files: append(javaFiles, local[0]), LastUpdated: newer})
	if got := snapshotDocument("g", "a", "1.0.1-SNAPSHOT", merged); got != want {
		t.Fatalf("got:\n%s", got)
	}
	// A document of another version is not merged in.
	if _, err := mergeSnapshot(snapshotListing{}, "2.0-SNAPSHOT", []byte(java)); !errors.Is(err, errNotMetadata) {
		t.Errorf("another version: %v", err)
	}
}
