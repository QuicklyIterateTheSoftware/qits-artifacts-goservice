package maven

import (
	"sort"
	"strconv"
	"strings"
	"time"
)

// The derived maven-metadata.xml documents. They are built as text on every
// read and never stored. The text must match the Java service byte for byte:
// the checksum files beside the document hash it.

const lastUpdatedLayout = "20060102150405"

// artifactListing is what an artifact-level document says.
type artifactListing struct {
	// Versions are distinct version directories, in any order.
	Versions    []string
	LastUpdated time.Time
}

// snapshotListing is what a version-level document of a -SNAPSHOT directory says.
type snapshotListing struct {
	Files       []SnapshotFile
	LastUpdated time.Time
}

// artifactDocument renders the artifact-level document: every version
// directory under <group>/<artifact>.
func artifactDocument(groupID, artifactID string, l artifactListing) string {
	ordered := append([]string(nil), l.Versions...)
	sort.SliceStable(ordered, func(i, j int) bool { return CompareVersions(ordered[i], ordered[j]) < 0 })
	var doc strings.Builder
	doc.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<metadata>\n")
	doc.WriteString("  <groupId>" + escape(groupID) + "</groupId>\n")
	doc.WriteString("  <artifactId>" + escape(artifactID) + "</artifactId>\n")
	doc.WriteString("  <versioning>\n")
	if len(ordered) > 0 {
		doc.WriteString("    <latest>" + escape(ordered[len(ordered)-1]) + "</latest>\n")
		for i := len(ordered) - 1; i >= 0; i-- {
			if !IsSnapshotVersion(ordered[i]) {
				doc.WriteString("    <release>" + escape(ordered[i]) + "</release>\n")
				break
			}
		}
	}
	doc.WriteString("    <versions>\n")
	for _, version := range ordered {
		doc.WriteString("      <version>" + escape(version) + "</version>\n")
	}
	doc.WriteString("    </versions>\n")
	doc.WriteString("    <lastUpdated>" + l.LastUpdated.UTC().Format(lastUpdatedLayout) + "</lastUpdated>\n")
	doc.WriteString("  </versioning>\n</metadata>\n")
	return doc.String()
}

// sortSnapshotFiles orders by timestamp, build number, extension, classifier.
func sortSnapshotFiles(files []SnapshotFile) {
	sort.SliceStable(files, func(i, j int) bool {
		a, b := files[i], files[j]
		if c := compareUTF16(a.Timestamp, b.Timestamp, false); c != 0 {
			return c < 0
		}
		if a.BuildNumber != b.BuildNumber {
			return a.BuildNumber < b.BuildNumber
		}
		if c := compareUTF16(a.Extension, b.Extension, false); c != 0 {
			return c < 0
		}
		return compareUTF16(a.Classifier, b.Classifier, false) < 0
	})
}

// snapshotDocument renders the version-level document of a -SNAPSHOT
// directory: one <snapshotVersion> per timestamped file. l.Files is not empty.
func snapshotDocument(groupID, artifactID, version string, l snapshotListing) string {
	base := strings.TrimSuffix(version, snapshotSuffix)
	ordered := append([]SnapshotFile(nil), l.Files...)
	sortSnapshotFiles(ordered)
	newest := ordered[len(ordered)-1]
	var doc strings.Builder
	doc.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<metadata>\n")
	doc.WriteString("  <groupId>" + escape(groupID) + "</groupId>\n")
	doc.WriteString("  <artifactId>" + escape(artifactID) + "</artifactId>\n")
	doc.WriteString("  <version>" + escape(version) + "</version>\n")
	doc.WriteString("  <versioning>\n")
	doc.WriteString("    <snapshot>\n")
	doc.WriteString("      <timestamp>" + newest.Timestamp + "</timestamp>\n")
	doc.WriteString("      <buildNumber>" + strconv.Itoa(newest.BuildNumber) + "</buildNumber>\n")
	doc.WriteString("    </snapshot>\n")
	doc.WriteString("    <lastUpdated>" + l.LastUpdated.UTC().Format(lastUpdatedLayout) + "</lastUpdated>\n")
	doc.WriteString("    <snapshotVersions>\n")
	for _, file := range ordered {
		doc.WriteString("      <snapshotVersion>\n")
		if file.Classifier != "" {
			doc.WriteString("        <classifier>" + escape(file.Classifier) + "</classifier>\n")
		}
		doc.WriteString("        <extension>" + escape(file.Extension) + "</extension>\n")
		doc.WriteString("        <value>" + escape(file.Value(base)) + "</value>\n")
		doc.WriteString("        <updated>" + strings.ReplaceAll(file.Timestamp, ".", "") + "</updated>\n")
		doc.WriteString("      </snapshotVersion>\n")
	}
	doc.WriteString("    </snapshotVersions>\n")
	doc.WriteString("  </versioning>\n</metadata>\n")
	return doc.String()
}

// escape is the Java service's escape: & < > only, no quotes.
func escape(text string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(text)
}
