package maven

import (
	"math/rand"
	"slices"
	"sort"
	"testing"
)

// The cases of the Java MavenValueTypesTest, as tables.

func TestParsePath(t *testing.T) {
	p, ok := ParsePath("eu/wohlben/qits/qits-eventstream/1.0.0/qits-eventstream-1.0.0.jar")
	want := ArtifactPath{
		Path:    "eu/wohlben/qits/qits-eventstream/1.0.0/qits-eventstream-1.0.0.jar",
		GroupID: "eu.wohlben.qits", ArtifactID: "qits-eventstream", Version: "1.0.0", File: "qits-eventstream-1.0.0.jar",
	}
	if !ok || p != want {
		t.Fatalf("got %+v %v", p, ok)
	}
	for path, want := range map[string]bool{
		"eu/wohlben/qits/qits-eventstream/1.0.0/something-else-1.0.0.jar": false, // the file must start with the artifact
		"g/a/1.0.0/a-1.0.0.pom":                   true,
		"g/a/1.0.0/a-1.0.0-sources.jar":           true,
		"g/a/1.0.0":                               false,
		"a/1.0.0/a-1.0.0.jar":                     false, // no group segment
		"g//a/1.0.0/a-1.0.0.jar":                  false, // an empty group segment
		"g/a/1.0.0/a-1.0.0.jar/":                  true,  // Java's split drops the trailing empty part
		"g/a//a-1.0.0.jar":                        false,
		"eu/wohlben/lonely.jar":                   false,
		"g/a/1.0.1-SNAPSHOT/a-1.0.1-SNAPSHOT.jar": true,
		"g/a/1.0/a.jar":                           false,
		"":                                        false,
	} {
		if _, ok := ParsePath(path); ok != want {
			t.Errorf("ParsePath(%q) ok = %v, want %v", path, ok, want)
		}
	}
}

func TestMetadataAndChecksumNames(t *testing.T) {
	if !isMetadata("maven-metadata.xml") || isMetadata("maven-metadata.xml.sha1") {
		t.Error("isMetadata")
	}
	for file, want := range map[string]string{
		"maven-metadata.xml.sha1":   "sha1",
		"maven-metadata.xml.sha256": "sha256",
		"maven-metadata.xml":        "",
		"a-1.0.0.jar":               "",
		"maven-metadata.xml.asc":    "",
	} {
		if got := metadataChecksumAlgorithm(file); got != want {
			t.Errorf("metadataChecksumAlgorithm(%q) = %q, want %q", file, got, want)
		}
	}
	for file, want := range map[string]string{
		"a-1.0.0.jar.md5":    "md5",
		"a-1.0.0.jar.sha1":   "sha1",
		"a-1.0.0.pom.sha256": "sha256",
		"a-1.0.0.jar.sha512": "sha512",
		"a-1.0.0.jar":        "",
		"a-1.0.0.jar.asc":    "", // a signature is not a checksum
	} {
		if got := checksumAlgorithm(file); got != want {
			t.Errorf("checksumAlgorithm(%q) = %q, want %q", file, got, want)
		}
	}
	if fileOf("a/b/c") != "c" || fileOf("c") != "c" || directoryOf("a/b/c") != "a/b" || directoryOf("c") != "" {
		t.Error("fileOf / directoryOf")
	}
}

func TestTimestampedSnapshotNames(t *testing.T) {
	s, ok := ParseTimestampedSnapshot("qits-eventstream", "1.0.1-SNAPSHOT", "qits-eventstream-1.0.1-20260802.123456-3.jar")
	if !ok || s != (SnapshotFile{Extension: "jar", Timestamp: "20260802.123456", BuildNumber: 3}) || s.Value("1.0.1") != "1.0.1-20260802.123456-3" {
		t.Fatalf("got %+v %v", s, ok)
	}
	s, ok = ParseTimestampedSnapshot("qits-eventstream", "1.0.1-SNAPSHOT", "qits-eventstream-1.0.1-20260802.124501-4-sources.jar")
	if !ok || s.Classifier != "sources" || s.Extension != "jar" || s.BuildNumber != 4 {
		t.Fatalf("classified: %+v %v", s, ok)
	}
	for _, c := range []struct {
		version, file string
		want          bool
	}{
		{"1.0.1-SNAPSHOT", "qits-eventstream-1.0.1-SNAPSHOT.jar", false},         // the literal name
		{"1.0.1-SNAPSHOT", "qits-eventstream-1.0.1-SNAPSHOT-sources.jar", false}, // the literal name with a classifier
		{"1.0.1", "qits-eventstream-1.0.1-20260802.123456-3.jar", false},         // a release version
		{"1.0.1-SNAPSHOT", "qits-eventstream-1.0.1-20260802.123456-3.tar.gz", false},
		{"1.0.1-SNAPSHOT", "qits-eventstream-1.0.1-20260802.123456-3-dist.tar.gz", true}, // classifier "dist.tar"
		{"1.0.1-SNAPSHOT", "qits-eventstream-1.0.1-2026080.123456-3.jar", false},
		{"1.0.1-SNAPSHOT", "qits-eventstream-1.0.1-20260802.123456-3", false},
		{"1.0.1-SNAPSHOT", "qits-eventstream-1.0.1-20260802.123456-99999999999.jar", false}, // Java: a 500
		{"1.0.1-SNAPSHOT", "other-1.0.1-20260802.123456-3.jar", false},
	} {
		if _, ok := ParseTimestampedSnapshot("qits-eventstream", c.version, c.file); ok != c.want {
			t.Errorf("%s %s: ok = %v, want %v", c.version, c.file, ok, c.want)
		}
	}
}

func TestMutablePaths(t *testing.T) {
	for path, want := range map[string]bool{
		"g/a/1.0.1-SNAPSHOT/a-1.0.1-SNAPSHOT.jar":          true, // the literal name is the moving target
		"g/a/1.0.1-SNAPSHOT/a-1.0.1-SNAPSHOT-sources.jar":  true,
		"g/a/1.0.1-SNAPSHOT/a-1.0.1-20260802.123456-3.jar": false, // unique by construction
		"g/a/1.0.0/a-1.0.0.jar":                            false, // a release
		"g/a/1.0.0/a-1.0.0.pom":                            false,
		"g/a/1.0.1-SNAPSHOT/b.jar":                         false, // does not parse
	} {
		if got := isMutablePath(path); got != want {
			t.Errorf("isMutablePath(%q) = %v, want %v", path, got, want)
		}
	}
	pom, _ := ParsePath("g/a/1.0.0/a-1.0.0.pom")
	jar, _ := ParsePath("g/a/1.0.0/a-1.0.0.jar")
	snapshot, _ := ParsePath("g/a/1.0.0-SNAPSHOT/a-1.0.0-SNAPSHOT.pom")
	if !pom.isReleasePom() || jar.isReleasePom() || snapshot.isReleasePom() {
		t.Error("isReleasePom")
	}
}

func assertOrdered(t *testing.T, versions ...string) {
	t.Helper()
	for seed := range int64(20) {
		shuffled := slices.Clone(versions)
		rand.New(rand.NewSource(seed)).Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
		sort.SliceStable(shuffled, func(i, j int) bool { return CompareVersions(shuffled[i], shuffled[j]) < 0 })
		if !slices.Equal(shuffled, versions) {
			t.Fatalf("got %v, want %v", shuffled, versions)
		}
	}
}

func TestVersionOrder(t *testing.T) {
	// Numbers compare as numbers.
	assertOrdered(t, "1.0.0", "1.0.9", "1.0.10")
	assertOrdered(t, "2026.801.85447", "2026.801.85448") // the platform's calver
	assertOrdered(t, "2026.919.80759", "2026.1002.102845", "2026.1102.235059")
	// A snapshot sorts below its own release, and above an older release.
	assertOrdered(t, "1.0.0", "1.0.1-SNAPSHOT", "1.0.1")
	// The qualifier ladder.
	assertOrdered(t, "1.0.0-alpha", "1.0.0-beta", "1.0.0-rc", "1.0.0")
	assertOrdered(t, "1.0-a", "1.0-B", "1.0-milestone", "1.0-CR", "1.0-SNAPSHOT", "1.0", "1.0-sp", "1.0-qits-custom", "1.0-rc-1")
	// What cannot be ordered sorts last, and the order stays total.
	assertOrdered(t, "9.9.9", "not.a.version")
	assertOrdered(t, "1.0.0", "1.0.0-qits-custom")
	assertOrdered(t, "1.0", "2.0", "1.0x", "a.b", "x.y")
	// Longer than 64 bits: Java fails here; this order does not.
	assertOrdered(t, "1.99999999999999999999", "1.100000000000000000000")

	for _, c := range []struct {
		left, right string
		want        int
	}{
		{"1.0", "1.0.0", 0}, // a missing number is zero
		{"1.0", "1.0", 0},
		{"1.", "1", 0},   // Java's split drops the trailing empty token
		{"1..2", "9", 1}, // an empty token: not numeric, so last
		{"", "1", 1},     // empty: not numeric
		{"-x", "1", 1},   // an empty main part
		{"01.0", "1.0", 0},
		{"1.0-RC", "1.0-rc", 0},    // same rank, same text when case is ignored
		{"1.0-foo", "1.0-FOP", -1}, // unknown qualifiers: text, case ignored
		{"1.0-rc", "1.0-cr", 1},    // same rank: text decides
		{"1.0-SNAPSHOT", "1.0-snapshot", 0},
		{"x.y", "a.b", 1},
		{"a.b", "x.y", -1},
		{"B", "a", -1}, // not numeric: plain string order, case counts
	} {
		got := CompareVersions(c.left, c.right)
		if sign(got) != c.want {
			t.Errorf("CompareVersions(%q, %q) = %d, want %d", c.left, c.right, got, c.want)
		}
		if back := CompareVersions(c.right, c.left); sign(back) != -c.want {
			t.Errorf("CompareVersions(%q, %q) = %d: not the opposite", c.right, c.left, back)
		}
	}
}

func sign(n int) int {
	switch {
	case n < 0:
		return -1
	case n > 0:
		return 1
	}
	return 0
}

// Java's String.compareTo counts UTF-16 units: a character outside the
// basic plane sorts below U+FF5E there, and above it in UTF-8 bytes.
func TestStringOrderIsUTF16(t *testing.T) {
	if compareUTF16("\U0001F600", "～", false) >= 0 {
		t.Error("a surrogate pair must sort below U+FF5E")
	}
	if compareUTF16("ab", "abc", false) >= 0 || compareUTF16("abc", "ab", false) <= 0 || compareUTF16("É", "é", true) != 0 {
		t.Error("length and case folding")
	}
}
