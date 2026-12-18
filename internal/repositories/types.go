package repositories

import (
	"sort"
	"strings"
)

// Type is one kind of repository.
type Type struct {
	// Key is the stored form, in the repository table: MAVEN_PACKAGES.
	Key string
	// Dir is the first directory of the type on the volume: /data/<Dir>/<repository>/...
	// The OCI engine is the exception: its digest store is rooted at /data/oci
	// and holds every OCI repository.
	Dir string
}

// Wire is the form on the API: the key in lower case with dashes
// (maven-packages).
func (t Type) Wire() string { return strings.ReplaceAll(strings.ToLower(t.Key), "_", "-") }

// The eleven types this service serves. All are hosted; the proxy types
// (MAVEN_PROXY, NPM_PROXY, GO_PROXY, OCI_MIRROR) belong to qits-mirror and
// are refused here.
var (
	CIScreenshots  = Type{"CI_SCREENSHOTS", "blobs"}
	CIVideos       = Type{"CI_VIDEOS", "blobs"}
	CIBaselines    = Type{"CI_BASELINES", "blobs"}
	OCIImages      = Type{"OCI_IMAGES", "oci"}
	NPMPackages    = Type{"NPM_PACKAGES", "npm"}
	MavenPackages  = Type{"MAVEN_PACKAGES", "maven"}
	DaemonBinaries = Type{"DAEMON_BINARIES", "daemons"}
	Docs           = Type{"DOCS", "docs"}
	SBOMs          = Type{"SBOMS", "sboms"}
	GoModules      = Type{"GO_MODULES", "go"}
	// APKPackages are Android packages (internal/apk, qits-4176).
	APKPackages = Type{"APK_PACKAGES", "apk"}
)

// Types are all registered types.
var Types = []Type{CIScreenshots, CIVideos, CIBaselines, OCIImages, NPMPackages, MavenPackages, DaemonBinaries, Docs, SBOMs, GoModules, APKPackages}

// KeyOf turns the wire form or the stored form into the stored key: trimmed,
// upper case, dashes to underscores. "ci-screenshots", "CI_SCREENSHOTS" and
// " Ci-Screenshots " are the same.
func KeyOf(name string) string {
	return strings.ReplaceAll(strings.ToUpper(strings.TrimSpace(name)), "-", "_")
}

// TypeOf finds a registered type by its stored key.
func TypeOf(key string) (Type, bool) {
	for _, t := range Types {
		if t.Key == key {
			return t, true
		}
	}
	return Type{}, false
}

// registeredKeys is the sorted list in the unknown-type message.
func registeredKeys() string {
	keys := make([]string, 0, len(Types))
	for _, t := range Types {
		keys = append(keys, t.Key)
	}
	sort.Strings(keys)
	return "[" + strings.Join(keys, ", ") + "]"
}

// Seed is one repository made at start.
type Seed struct {
	Name string
	Type Type
}

// Seeds are the hosted repositories: the Java service's ten, in its order,
// then apk (qits-4176). The names are constants: no setting renames or adds
// one.
var Seeds = []Seed{
	{"ci-screenshots", CIScreenshots},
	{"ci-videos", CIVideos},
	{"ci-baselines", CIBaselines},
	{"qits", OCIImages},
	{"npm", NPMPackages},
	{"maven", MavenPackages},
	{"daemons", DaemonBinaries},
	{"docs", Docs},
	{"sboms", SBOMs},
	{"go", GoModules},
	{"apk", APKPackages},
}
