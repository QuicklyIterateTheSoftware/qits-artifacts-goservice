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
	// Proxy reports whether this type is a read-only pull-through cache.
	Proxy bool
}

// Wire is the form on the API: the key in lower case with dashes
// (maven-packages).
func (t Type) Wire() string { return strings.ReplaceAll(strings.ToLower(t.Key), "_", "-") }

// The seventeen types this service serves: eleven hosted types and six
// pull-through cache types.
var (
	CIScreenshots  = Type{Key: "CI_SCREENSHOTS", Dir: "blobs"}
	CIVideos       = Type{Key: "CI_VIDEOS", Dir: "blobs"}
	CIBaselines    = Type{Key: "CI_BASELINES", Dir: "blobs"}
	OCIImages      = Type{Key: "OCI_IMAGES", Dir: "oci"}
	NPMPackages    = Type{Key: "NPM_PACKAGES", Dir: "npm"}
	MavenPackages  = Type{Key: "MAVEN_PACKAGES", Dir: "maven"}
	DaemonBinaries = Type{Key: "DAEMON_BINARIES", Dir: "daemons"}
	Docs           = Type{Key: "DOCS", Dir: "docs"}
	SBOMs          = Type{Key: "SBOMS", Dir: "sboms"}
	GoModules      = Type{Key: "GO_MODULES", Dir: "go"}
	// APKPackages are Android packages (internal/apk, qits-4176).
	APKPackages = Type{Key: "APK_PACKAGES", Dir: "apk"}
	// Pull-through cache types (qits-4207).
	NPMProxy   = Type{Key: "NPM_PROXY", Dir: "npm", Proxy: true}
	MavenProxy = Type{Key: "MAVEN_PROXY", Dir: "maven", Proxy: true}
	GoProxy    = Type{Key: "GO_PROXY", Dir: "go", Proxy: true}
	OCIMirror  = Type{Key: "OCI_MIRROR", Dir: "oci", Proxy: true}
	PyPIProxy  = Type{Key: "PYPI_PROXY", Dir: "pypi", Proxy: true}
	// HuggingFaceProxy is the cache of Hugging Face models (qits-4723).
	HuggingFaceProxy = Type{Key: "HUGGINGFACE_PROXY", Dir: "huggingface", Proxy: true}
)

// Types are all registered types.
var Types = []Type{
	CIScreenshots, CIVideos, CIBaselines, OCIImages, NPMPackages, MavenPackages,
	DaemonBinaries, Docs, SBOMs, GoModules, APKPackages,
	NPMProxy, MavenProxy, GoProxy, OCIMirror, PyPIProxy, HuggingFaceProxy,
}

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

// Seeds are the hosted repositories (eleven) plus the nine pull-through
// cache repositories. The names are constants: no setting renames or adds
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
	{"npmjs", NPMProxy},
	{"central", MavenProxy},
	{"google", MavenProxy},
	{"golang", GoProxy},
	{"hub", OCIMirror},
	{"quay", OCIMirror},
	{"redhat", OCIMirror},
	{"pypi", PyPIProxy},
	{"hf", HuggingFaceProxy},
}
