package maven

import (
	"regexp"
	"strconv"
	"strings"
)

// MetadataFile is the one file name that is derived and never stored.
const MetadataFile = "maven-metadata.xml"

// checksumSuffixes are the four checksum files of a stored file, in the
// order the Java service tests them.
var checksumSuffixes = []string{".md5", ".sha1", ".sha256", ".sha512"}

// ArtifactPath is a repository-relative path with its coordinates.
type ArtifactPath struct {
	// Path is <group path>/<artifact>/<version>/<file>.
	Path string
	// GroupID has dots: eu.wohlben.qits.
	GroupID, ArtifactID string
	// Version is the version directory: 1.0.0 or 1.0.1-SNAPSHOT.
	Version string
	File    string
}

// fileOf returns the last segment of a path.
func fileOf(path string) string {
	return path[strings.LastIndexByte(path, '/')+1:]
}

// directoryOf returns everything before the last segment, or "".
func directoryOf(path string) string {
	i := strings.LastIndexByte(path, '/')
	if i < 0 {
		return ""
	}
	return path[:i]
}

func isMetadata(file string) bool { return file == MetadataFile }

// metadataChecksumAlgorithm returns the algorithm of maven-metadata.xml.<alg>, or "".
func metadataChecksumAlgorithm(file string) string {
	if strings.HasPrefix(file, MetadataFile+".") {
		return checksumAlgorithm(file[len(MetadataFile):])
	}
	return ""
}

// checksumAlgorithm returns the algorithm of a checksum file name
// (x-1.0.jar.sha256 gives sha256), or "". Only md5, sha1, sha256 and sha512
// are checksums; ".asc" is an ordinary file.
func checksumAlgorithm(file string) string {
	for _, suffix := range checksumSuffixes {
		if strings.HasSuffix(file, suffix) {
			return suffix[1:]
		}
	}
	return ""
}

// javaSplit splits as Java's String.split does: trailing empty parts are
// dropped. (An empty input gives one empty part there; no caller depends
// on that.)
func javaSplit(s, sep string) []string {
	parts := strings.Split(s, sep)
	for len(parts) > 0 && parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	return parts
}

// ParsePath splits a repository-relative path into its coordinates. ok is
// false when the path is not <group segments>/<artifact>/<version>/<file>
// with the file starting with "<artifact>-".
func ParsePath(path string) (p ArtifactPath, ok bool) {
	seg := javaSplit(path, "/")
	if len(seg) < 4 {
		return p, false
	}
	file, version, artifact := seg[len(seg)-1], seg[len(seg)-2], seg[len(seg)-3]
	if artifact == "" || version == "" || file == "" || !strings.HasPrefix(file, artifact+"-") {
		return p, false
	}
	group := seg[:len(seg)-3]
	for _, s := range group {
		if s == "" {
			return p, false
		}
	}
	return ArtifactPath{Path: path, GroupID: strings.Join(group, "."), ArtifactID: artifact, Version: version, File: file}, true
}

const snapshotSuffix = "-SNAPSHOT"

// IsSnapshotVersion reports whether a version directory ends with -SNAPSHOT.
func IsSnapshotVersion(version string) bool { return strings.HasSuffix(version, snapshotSuffix) }

// SnapshotFile is a timestamped snapshot file name, parsed:
// <artifact>-<base version>-<yyyyMMdd.HHmmss>-<build>[-<classifier>].<extension>.
type SnapshotFile struct {
	Extension string
	// Classifier is "" when the file has none.
	Classifier string
	// Timestamp is yyyyMMdd.HHmmss.
	Timestamp   string
	BuildNumber int
}

// Value is what a resolver downloads: 1.0.1-20260802.123456-3.
func (s SnapshotFile) Value(baseVersion string) string {
	return baseVersion + "-" + s.Timestamp + "-" + strconv.Itoa(s.BuildNumber)
}

var timestampedSnapshot = regexp.MustCompile(`^(\d{8}\.\d{6})-(\d+)(?:-(.+))?\.([A-Za-z0-9]+)$`)

// ParseTimestampedSnapshot parses file as a timestamped snapshot of
// artifactID at version. ok is false when it is not one, also when the
// version is not a -SNAPSHOT.
//
// A build number that does not fit an int is "not one" here. The Java
// service fails with a 500 on such a name.
func ParseTimestampedSnapshot(artifactID, version, file string) (s SnapshotFile, ok bool) {
	if !IsSnapshotVersion(version) {
		return s, false
	}
	prefix := artifactID + "-" + strings.TrimSuffix(version, snapshotSuffix) + "-"
	if !strings.HasPrefix(file, prefix) {
		return s, false
	}
	return parseSnapshotTail(file[len(prefix):])
}

// parseSnapshotTail parses <yyyyMMdd.HHmmss>-<build>[-<classifier>].<extension>.
func parseSnapshotTail(tail string) (s SnapshotFile, ok bool) {
	// The Java pattern's "." also stops at a line end; a file name with one
	// is not a snapshot name there either.
	if strings.ContainsAny(tail, "\n\r\u0085  ") {
		return s, false
	}
	m := timestampedSnapshot.FindStringSubmatch(tail)
	if m == nil {
		return s, false
	}
	build, err := strconv.ParseInt(m[2], 10, 32)
	if err != nil {
		return s, false
	}
	return SnapshotFile{Extension: m[4], Classifier: m[3], Timestamp: m[1], BuildNumber: int(build)}, true
}

// IsMutable reports whether a parsed path may be overwritten: any file in a
// -SNAPSHOT directory that is not a timestamped snapshot file (the literal
// a-1.0.1-SNAPSHOT.jar). Release files and timestamped files are immutable.
func (p ArtifactPath) IsMutable() bool {
	if !IsSnapshotVersion(p.Version) {
		return false
	}
	_, timestamped := ParseTimestampedSnapshot(p.ArtifactID, p.Version, p.File)
	return !timestamped
}

// isMutablePath is IsMutable for a raw path; false when it does not parse.
func isMutablePath(path string) bool {
	p, ok := ParsePath(path)
	return ok && p.IsMutable()
}

// isReleasePom: <artifact>-<version>.pom in a version directory that is not
// a snapshot. The content hash is recorded on this file only.
func (p ArtifactPath) isReleasePom() bool {
	return !IsSnapshotVersion(p.Version) && p.File == p.ArtifactID+"-"+p.Version+".pom"
}
