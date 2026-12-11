package maven

import (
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
