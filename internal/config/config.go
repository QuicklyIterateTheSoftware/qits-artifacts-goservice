// Package config holds every setting of the service. Load reads them from
// the environment; tests build a Config directly.
//
// There is no open mode: a setting the service cannot run without stops the
// start, and no flag turns the credential check off.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Required are the settings the service cannot start without. The deployer
// sets them from `resources:` in .config/qits/deployments.yml.
var Required = []string{
	"QITS_RESOURCE_DB_URL",
	"QITS_RESOURCE_EVENTSTREAM_URL",
	"QITS_RESOURCE_IDP_CLIENT_ID",
	"QITS_RESOURCE_IDP_CLIENT_SECRET",
	// The gate needs the domain: the login page of a browser session and
	// the CORS rule are built from it.
	"QITS_DOMAIN",
}

// The size caps of the Java service (java-surface.md, 14.6 and 18.8).
const (
	// BodyCeiling is the largest declared Content-Length any route accepts:
	// 2 GiB (the OCI layer cap) plus 64 MiB. A longer request gets a bare 413.
	BodyCeiling = 2112 << 20
	MiB         = 1 << 20
	// DefaultIdle is the upload idle timeout and the download stall timeout.
	DefaultIdle = time.Minute
	// DefaultTempMaxAge is the age at which a leftover temp file is removed.
	DefaultTempMaxAge = 24 * time.Hour
)

// Limits are the per-family upload caps, in bytes.
type Limits struct {
	Body                int64 // QITS_ARTIFACTS_MAX_BODY_SIZE
	OCILayer            int64 // QITS_ARTIFACTS_OCI_MAX_LAYER_SIZE
	OCIManifest         int64 // QITS_ARTIFACTS_OCI_MAX_MANIFEST_SIZE
	NPMPublish          int64 // QITS_ARTIFACTS_NPM_MAX_PUBLISH_SIZE
	Maven               int64 // QITS_ARTIFACTS_MAVEN_MAX_ARTIFACT_SIZE
	GoZip               int64 // QITS_ARTIFACTS_GO_MAX_ZIP_SIZE
	Daemon              int64 // QITS_ARTIFACTS_DAEMON_MAX_BINARY_SIZE
	Docs                int64 // QITS_ARTIFACTS_DOCS_MAX_BUNDLE_SIZE: the unpacked bytes of one docs bundle
	SBOM                int64 // QITS_ARTIFACTS_SBOM_MAX_SIZE
	APK                 int64 // QITS_ARTIFACTS_APK_MAX_SIZE
	PyPIFile            int64 // QITS_ARTIFACTS_PYPI_MAX_FILE_SIZE
	PyPIIndex           int64 // QITS_ARTIFACTS_PYPI_MAX_INDEX_SIZE: one project page of the upstream, unpacked
	HuggingFaceFile     int64 // QITS_ARTIFACTS_HUGGINGFACE_MAX_FILE_SIZE
	HuggingFaceDocument int64 // QITS_ARTIFACTS_HUGGINGFACE_MAX_DOCUMENT_SIZE: one API answer of the upstream, unpacked
}

// DefaultLimits are the Java service's values.
func DefaultLimits() Limits {
	return Limits{
		Body:                BodyCeiling,
		OCILayer:            2048 * MiB,
		OCIManifest:         4 * MiB,
		NPMPublish:          32 * MiB,
		Maven:               512 * MiB,
		GoZip:               500 * MiB,
		Daemon:              256 * MiB,
		Docs:                1024 * MiB,
		SBOM:                16 * MiB,
		APK:                 256 * MiB,
		PyPIFile:            1024 * MiB,
		PyPIIndex:           64 * MiB,
		HuggingFaceFile:     4096 * MiB,
		HuggingFaceDocument: 16 * MiB,
	}
}

// Ingress are the switches of direct ingress.
type Ingress struct {
	// TLS: serve 443 with the deployer's certificate when it hands one over
	// (QITS_INGRESS_TLS_ENABLED, default true).
	TLS bool
	// CORS: the edge's CORS rules (QITS_INGRESS_CORS_ENABLED, default true).
	CORS bool
}

// Config is every setting.
type Config struct {
	// Addr and TLSAddr are the listen addresses (QITS_HTTP_ADDR, QITS_HTTPS_ADDR).
	Addr, TLSAddr string
	// Domain is the platform domain (QITS_DOMAIN). It builds the CORS rule,
	// the login redirect and the default Go module prefix.
	Domain string
	// GoPrefix is QITS_GO_MODULE_PREFIX, empty when unset: the prefix the
	// sources' go.mod files carry, on a platform of another domain than
	// theirs (qits-4823). Read it through GoModulePrefix.
	GoPrefix string
	// DataDir is the volume (QITS_ARTIFACTS_DATA_DIR, default /data).
	DataDir string
	// DBRetryDeadline is how long a statement waits for a database that is
	// away (QITS_ARTIFACTS_DB_RETRY_DEADLINE, default 15s).
	DBRetryDeadline time.Duration
	// UploadIdleTimeout ends an upload whose client sends nothing for this
	// long; DownloadStallTimeout ends a download whose client takes nothing.
	// Both 1 minute in the Java service.
	UploadIdleTimeout, DownloadStallTimeout time.Duration
	// TempMaxAge is how old a leftover temp file must be before the sweep
	// removes it (QITS_ARTIFACTS_TEMP_MAX_AGE, default 24h, the Java staging TTL).
	TempMaxAge time.Duration
	// SeedRepositories makes the ten hosted repositories at start
	// (QITS_ARTIFACTS_STARTUP_SEED_ENABLED, default true).
	SeedRepositories bool
	// AccessLog is a file that gets one line per request, "<METHOD> <URI>
	// <status>" (QITS_ARTIFACTS_ACCESS_LOG_FILE). Empty: none. The Java
	// service's user stories read such a file.
	AccessLog string
	Limits    Limits
	Ingress   Ingress
	// PublicClaim turns the claim of /artifacts/public/apk, /artifacts/public/cli
	// and /artifacts/public/companion on qits-public on
	// (QITS_PUBLIC_CLAIM_ENABLED, default true; qits-4176). It needs a
	// public address (QITS_DOMAIN) too.
	PublicClaim bool
	Mirror      Mirror
}

// Mirror holds settings for the pull-through caches and mirror eviction GC.
type Mirror struct {
	NPMUpstream             string
	NPMPackumentTTL         time.Duration
	NPMPackumentConcurrency int
	MavenUpstream           string
	MavenUpstreams          map[string]string
	MavenMetadataTTL        time.Duration
	GoUpstream              string
	GoSumdbName             string
	GoSumdbUpstream         string
	GoDocumentTTL           time.Duration
	OCIEndpointOverride     string
	OCITagTTL               time.Duration
	// OCITagListTTL is how long the upstream tag list of a mirrored image
	// is kept in memory before GET /v2/<name>/tags/list asks the upstream
	// again (QITS_ARTIFACTS_OCI_MIRROR_TAGLIST_TTL, default 1h).
	OCITagListTTL      time.Duration
	OCIManifestTimeout time.Duration
	OCIBlobTimeout     time.Duration
	// PyPIUpstream has the project pages, PyPIFilesUpstream the files. A
	// page may name files below PyPIFilesUpstream only.
	PyPIUpstream        string
	PyPIFilesUpstream   string
	PyPIIndexTTL        time.Duration
	HuggingFaceUpstream string
	// HuggingFaceRedirectHosts are the hosts, beside the upstream's own, that
	// it may redirect a download to. ".hf.co" is every host below hf.co.
	HuggingFaceRedirectHosts []string
	// HuggingFaceRefTTL is how long a branch or a tag stays at its commit.
	HuggingFaceRefTTL     time.Duration
	EvictionEnabled       bool
	EvictionDryRun        bool
	EvictionWindows       map[string]time.Duration // wire type -> duration
	EvictionOCIConfigPins []string
	// EvictionHuggingFacePins are the models the eviction keeps, <namespace>/<name>@<commit>.
	EvictionHuggingFacePins []string
	EvictionGracePeriod     time.Duration
}

// DefaultMirror returns the shipped pull-through cache and eviction defaults.
func DefaultMirror() Mirror {
	return Mirror{
		NPMUpstream:             "https://registry.npmjs.org",
		NPMPackumentTTL:         5 * time.Minute,
		NPMPackumentConcurrency: 4,
		MavenUpstream:           "https://repo1.maven.org/maven2",
		MavenUpstreams: map[string]string{
			"central": "https://repo1.maven.org/maven2",
			"google":  "https://maven.google.com",
		},
		MavenMetadataTTL:         time.Hour,
		GoUpstream:               "https://proxy.golang.org",
		GoSumdbName:              "sum.golang.org",
		GoSumdbUpstream:          "https://sum.golang.org",
		GoDocumentTTL:            30 * time.Minute,
		OCITagTTL:                time.Hour,
		OCITagListTTL:            time.Hour,
		OCIManifestTimeout:       30 * time.Second,
		OCIBlobTimeout:           10 * time.Minute,
		PyPIUpstream:             "https://pypi.org/simple",
		PyPIFilesUpstream:        "https://files.pythonhosted.org/packages",
		PyPIIndexTTL:             10 * time.Minute,
		HuggingFaceUpstream:      "https://huggingface.co",
		HuggingFaceRedirectHosts: []string{".hf.co", ".huggingface.co"},
		HuggingFaceRefTTL:        10 * time.Minute,
		EvictionEnabled:          true,
		EvictionDryRun:           false,
		EvictionWindows: map[string]time.Duration{
			"npm-proxy":         30 * 24 * time.Hour,
			"maven-proxy":       90 * 24 * time.Hour,
			"go-proxy":          90 * 24 * time.Hour,
			"oci-mirror":        30 * 24 * time.Hour,
			"pypi-proxy":        90 * 24 * time.Hour,
			"huggingface-proxy": 90 * 24 * time.Hour,
		},
		EvictionOCIConfigPins: []string{
			"hub/nicolargo/glances:4.5.6-full",
			"moby/buildkit:v0.33.0",
		},
		// What qits-stt puts into its image: a cached image layer does not
		// ask for them, and the upstream may delete an old commit.
		EvictionHuggingFacePins: []string{
			"istupakov/parakeet-tdt-0.6b-v2-onnx@adf8a747f5575a5305f17542fba5c695b2adea18",
			"istupakov/silero-vad-onnx@b3e3ee3cce4c11ceb63b1a0b229d916069c1ddf6",
		},
		EvictionGracePeriod: 7 * 24 * time.Hour,
	}
}

const defaultMavenCentralFallback = "https://maven-central-eu.storage-download.googleapis.com/maven2"

// MavenUpstreamFor returns the upstream base URL configured for a maven-proxy repository.
func (m Mirror) MavenUpstreamFor(repository string) string {
	if u := strings.TrimSpace(m.MavenUpstreams[repository]); u != "" {
		return strings.TrimRight(u, "/")
	}
	return strings.TrimRight(m.MavenUpstream, "/")
}

// MavenUpstreamsFor returns the ordered upstream base URLs to try for a
// maven-proxy repository. For the default Maven Central upstream, Google's
// European Maven Central mirror is appended as a fallback on 429/5xx failures.
func (m Mirror) MavenUpstreamsFor(repository string) []string {
	primary := m.MavenUpstreamFor(repository)
	if primary == "" {
		return nil
	}
	if repository == "central" && primary == "https://repo1.maven.org/maven2" {
		return []string{primary, defaultMavenCentralFallback}
	}
	return []string{primary}
}

// goPrefixRule is a prefix QITS_GO_MODULE_PREFIX takes: qits.<a domain of two
// labels or more>, as every source names its modules. Anything else, such as
// github.com, would open the store to modules that are not the platform's.
var goPrefixRule = regexp.MustCompile(`^qits(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?){2,}$`)

// GoModulePrefix is the prefix of the platform's own Go modules:
// QITS_GO_MODULE_PREFIX, else qits.<QITS_DOMAIN>. Empty without either.
func (c Config) GoModulePrefix() string {
	if c.GoPrefix != "" || c.Domain == "" {
		return c.GoPrefix
	}
	return "qits." + c.Domain
}

// TempDir is where uploads are staged: on the volume, so a rename into place
// stays inside one filesystem.
func (c Config) TempDir() string { return filepath.Join(c.DataDir, ".tmp") }

// Load reads the configuration from the environment. It names every missing
// required setting in one error.
func Load() (Config, error) {
	var missing []string
	for _, name := range Required {
		if strings.TrimSpace(os.Getenv(name)) == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return Config{}, fmt.Errorf("config: missing %s", strings.Join(missing, ", "))
	}
	c := Config{
		Addr:      text("QITS_HTTP_ADDR", ":8080"),
		TLSAddr:   text("QITS_HTTPS_ADDR", ":443"),
		Domain:    strings.ToLower(strings.Trim(text("QITS_DOMAIN", ""), ".")),
		DataDir:   text("QITS_ARTIFACTS_DATA_DIR", "/data"),
		AccessLog: text("QITS_ARTIFACTS_ACCESS_LOG_FILE", ""),
		Limits:    DefaultLimits(),
		Mirror:    DefaultMirror(),
	}
	var err error
	fail := func(name string, e error) {
		if e != nil && err == nil {
			err = fmt.Errorf("config: %s: %w", name, e)
		}
	}
	dur := func(name string, def time.Duration) time.Duration {
		d, e := Duration(text(name, ""), def)
		fail(name, e)
		return d
	}
	flag := func(name string, def bool) bool {
		v := text(name, "")
		if v == "" {
			return def
		}
		b, e := strconv.ParseBool(v)
		fail(name, e)
		return b
	}
	size := func(name string, def int64) int64 {
		n, e := Size(text(name, ""), def)
		fail(name, e)
		return n
	}
	// Set but blank is refused too: it is a value that went missing.
	if v, ok := os.LookupEnv("QITS_GO_MODULE_PREFIX"); ok {
		if c.GoPrefix = strings.TrimSpace(v); !goPrefixRule.MatchString(c.GoPrefix) {
			fail("QITS_GO_MODULE_PREFIX", fmt.Errorf("%q is not a module prefix such as qits.example.org", v))
		}
	}
	c.DBRetryDeadline = dur("QITS_ARTIFACTS_DB_RETRY_DEADLINE", 15*time.Second)
	c.UploadIdleTimeout = dur("QITS_ARTIFACTS_UPLOAD_IDLE_TIMEOUT", DefaultIdle)
	c.DownloadStallTimeout = dur("QITS_ARTIFACTS_DOWNLOAD_STALL_TIMEOUT", DefaultIdle)
	c.TempMaxAge = dur("QITS_ARTIFACTS_TEMP_MAX_AGE", DefaultTempMaxAge)
	c.SeedRepositories = flag("QITS_ARTIFACTS_STARTUP_SEED_ENABLED", true)
	c.Ingress.TLS = flag("QITS_INGRESS_TLS_ENABLED", true)
	c.Ingress.CORS = flag("QITS_INGRESS_CORS_ENABLED", true)
	c.PublicClaim = flag("QITS_PUBLIC_CLAIM_ENABLED", true)
	c.Limits.Body = size("QITS_ARTIFACTS_MAX_BODY_SIZE", c.Limits.Body)
	c.Limits.OCILayer = size("QITS_ARTIFACTS_OCI_MAX_LAYER_SIZE", c.Limits.OCILayer)
	c.Limits.OCIManifest = size("QITS_ARTIFACTS_OCI_MAX_MANIFEST_SIZE", c.Limits.OCIManifest)
	c.Limits.NPMPublish = size("QITS_ARTIFACTS_NPM_MAX_PUBLISH_SIZE", c.Limits.NPMPublish)
	c.Limits.Maven = size("QITS_ARTIFACTS_MAVEN_MAX_ARTIFACT_SIZE", c.Limits.Maven)
	c.Limits.GoZip = size("QITS_ARTIFACTS_GO_MAX_ZIP_SIZE", c.Limits.GoZip)
	c.Limits.Daemon = size("QITS_ARTIFACTS_DAEMON_MAX_BINARY_SIZE", c.Limits.Daemon)
	c.Limits.Docs = size("QITS_ARTIFACTS_DOCS_MAX_BUNDLE_SIZE", c.Limits.Docs)
	c.Limits.SBOM = size("QITS_ARTIFACTS_SBOM_MAX_SIZE", c.Limits.SBOM)
	c.Limits.APK = size("QITS_ARTIFACTS_APK_MAX_SIZE", c.Limits.APK)
	c.Limits.PyPIFile = size("QITS_ARTIFACTS_PYPI_MAX_FILE_SIZE", c.Limits.PyPIFile)
	c.Limits.PyPIIndex = size("QITS_ARTIFACTS_PYPI_MAX_INDEX_SIZE", c.Limits.PyPIIndex)
	c.Limits.HuggingFaceFile = size("QITS_ARTIFACTS_HUGGINGFACE_MAX_FILE_SIZE", c.Limits.HuggingFaceFile)
	c.Limits.HuggingFaceDocument = size("QITS_ARTIFACTS_HUGGINGFACE_MAX_DOCUMENT_SIZE", c.Limits.HuggingFaceDocument)
	c.Mirror.NPMUpstream = strings.TrimRight(text("QITS_ARTIFACTS_NPM_PROXY_UPSTREAM", c.Mirror.NPMUpstream), "/")
	c.Mirror.NPMPackumentTTL = dur("QITS_ARTIFACTS_NPM_PROXY_PACKUMENT_TTL", c.Mirror.NPMPackumentTTL)
	if raw := text("QITS_ARTIFACTS_NPM_PROXY_PACKUMENT_CONCURRENCY", ""); raw != "" {
		n, e := strconv.Atoi(raw)
		if e != nil || n < 1 {
			fail("QITS_ARTIFACTS_NPM_PROXY_PACKUMENT_CONCURRENCY", fmt.Errorf("%q must be a positive integer", raw))
		} else {
			c.Mirror.NPMPackumentConcurrency = n
		}
	}
	c.Mirror.MavenUpstream = strings.TrimRight(text("QITS_ARTIFACTS_MAVEN_PROXY_UPSTREAM", c.Mirror.MavenUpstream), "/")
	c.Mirror.MavenUpstreams["central"] = c.Mirror.MavenUpstream
	if raw := text("QITS_ARTIFACTS_MAVEN_PROXY_UPSTREAMS", ""); raw != "" {
		for pair := range strings.SplitSeq(raw, ",") {
			repo, u, ok := strings.Cut(strings.TrimSpace(pair), "=")
			repo, u = strings.TrimSpace(repo), strings.TrimRight(strings.TrimSpace(u), "/")
			if !ok || repo == "" || u == "" {
				fail("QITS_ARTIFACTS_MAVEN_PROXY_UPSTREAMS", fmt.Errorf("invalid entry %q", pair))
				break
			}
			c.Mirror.MavenUpstreams[repo] = u
		}
	}
	for _, repo := range []string{"central", "google"} {
		if u := text("QITS_ARTIFACTS_MAVEN_PROXY_UPSTREAM_"+strings.ToUpper(repo), ""); u != "" {
			c.Mirror.MavenUpstreams[repo] = strings.TrimRight(u, "/")
		}
	}
	c.Mirror.MavenMetadataTTL = dur("QITS_ARTIFACTS_MAVEN_PROXY_METADATA_TTL", c.Mirror.MavenMetadataTTL)
	c.Mirror.GoUpstream = strings.TrimRight(text("QITS_ARTIFACTS_GO_PROXY_UPSTREAM", c.Mirror.GoUpstream), "/")
	c.Mirror.GoSumdbName = text("QITS_ARTIFACTS_GO_SUMDB_NAME", c.Mirror.GoSumdbName)
	c.Mirror.GoSumdbUpstream = strings.TrimRight(text("QITS_ARTIFACTS_GO_SUMDB_UPSTREAM", c.Mirror.GoSumdbUpstream), "/")
	c.Mirror.GoDocumentTTL = dur("QITS_ARTIFACTS_GO_PROXY_DOCUMENT_TTL", c.Mirror.GoDocumentTTL)
	c.Mirror.OCIEndpointOverride = strings.TrimRight(text("QITS_ARTIFACTS_OCI_MIRROR_ENDPOINT_OVERRIDE", ""), "/")
	c.Mirror.OCITagTTL = dur("QITS_ARTIFACTS_OCI_MIRROR_TAG_TTL", c.Mirror.OCITagTTL)
	c.Mirror.OCITagListTTL = dur("QITS_ARTIFACTS_OCI_MIRROR_TAGLIST_TTL", c.Mirror.OCITagListTTL)
	c.Mirror.OCIManifestTimeout = dur("QITS_ARTIFACTS_OCI_MIRROR_MANIFEST_TIMEOUT", c.Mirror.OCIManifestTimeout)
	c.Mirror.OCIBlobTimeout = dur("QITS_ARTIFACTS_OCI_MIRROR_BLOB_TIMEOUT", c.Mirror.OCIBlobTimeout)
	c.Mirror.PyPIUpstream = strings.TrimRight(text("QITS_ARTIFACTS_PYPI_PROXY_UPSTREAM", c.Mirror.PyPIUpstream), "/")
	c.Mirror.PyPIFilesUpstream = strings.TrimRight(text("QITS_ARTIFACTS_PYPI_PROXY_FILES_UPSTREAM", c.Mirror.PyPIFilesUpstream), "/")
	c.Mirror.PyPIIndexTTL = dur("QITS_ARTIFACTS_PYPI_PROXY_INDEX_TTL", c.Mirror.PyPIIndexTTL)
	c.Mirror.HuggingFaceUpstream = strings.TrimRight(text("QITS_ARTIFACTS_HUGGINGFACE_PROXY_UPSTREAM", c.Mirror.HuggingFaceUpstream), "/")
	c.Mirror.HuggingFaceRedirectHosts = list("QITS_ARTIFACTS_HUGGINGFACE_PROXY_REDIRECT_HOSTS", c.Mirror.HuggingFaceRedirectHosts)
	c.Mirror.HuggingFaceRefTTL = dur("QITS_ARTIFACTS_HUGGINGFACE_PROXY_REF_TTL", c.Mirror.HuggingFaceRefTTL)
	c.Mirror.EvictionEnabled = flag("QITS_MIRROR_EVICTION_ENABLED", c.Mirror.EvictionEnabled)
	c.Mirror.EvictionDryRun = flag("QITS_MIRROR_EVICTION_DRY_RUN", c.Mirror.EvictionDryRun)
	c.Mirror.EvictionGracePeriod = dur("QITS_MIRROR_EVICTION_GRACE_PERIOD", c.Mirror.EvictionGracePeriod)
	for _, wire := range []string{"npm-proxy", "maven-proxy", "go-proxy", "oci-mirror", "pypi-proxy", "huggingface-proxy"} {
		key := "QITS_MIRROR_EVICTION_WINDOW_" + strings.ToUpper(strings.ReplaceAll(wire, "-", "_"))
		c.Mirror.EvictionWindows[wire] = dur(key, c.Mirror.EvictionWindows[wire])
	}
	c.Mirror.EvictionOCIConfigPins = list("QITS_MIRROR_EVICTION_OCI_CONFIG_PINS", c.Mirror.EvictionOCIConfigPins)
	c.Mirror.EvictionHuggingFacePins = list("QITS_MIRROR_EVICTION_HUGGINGFACE_PINS", c.Mirror.EvictionHuggingFacePins)
	if err != nil {
		return Config{}, err
	}
	if c.Limits.Body < 64*MiB {
		return Config{}, fmt.Errorf("config: QITS_ARTIFACTS_MAX_BODY_SIZE must be at least 64M")
	}
	return c, nil
}

// list reads values separated by commas. Set but empty is no value at all.
func list(name string, def []string) []string {
	raw, ok := os.LookupEnv(name)
	if !ok {
		return def
	}
	var items []string
	for item := range strings.SplitSeq(raw, ",") {
		if s := strings.TrimSpace(item); s != "" {
			items = append(items, s)
		}
	}
	return items
}

func text(name, def string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}
	return def
}

// Duration reads "15s", and the Java spellings "15S", "PT15S", "P30D", "P1DT12H". Empty is def.
func Duration(v string, def time.Duration) (time.Duration, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return def, nil
	}
	upper := strings.ToUpper(v)
	if strings.HasPrefix(upper, "P") {
		rest := upper[1:]
		datePart, timePart, hasTime := strings.Cut(rest, "T")
		var days time.Duration
		if datePart != "" {
			if !strings.HasSuffix(datePart, "D") {
				return 0, fmt.Errorf("%q is not a duration such as P30D or 15s", v)
			}
			n, err := strconv.ParseInt(strings.TrimSuffix(datePart, "D"), 10, 64)
			if err != nil || n < 0 {
				return 0, fmt.Errorf("%q is not a duration such as P30D or 15s", v)
			}
			days = time.Duration(n) * 24 * time.Hour
		}
		var clock time.Duration
		if hasTime && timePart != "" {
			d, err := time.ParseDuration(strings.ToLower(timePart))
			if err != nil || d < 0 {
				return 0, fmt.Errorf("%q is not a duration such as P30D or 15s", v)
			}
			clock = d
		} else if !hasTime && datePart == "" {
			return 0, fmt.Errorf("%q is not a duration such as P30D or 15s", v)
		}
		return days + clock, nil
	}
	d, err := time.ParseDuration(strings.ToLower(v))
	if err != nil || d < 0 {
		return 0, fmt.Errorf("%q is not a duration such as 15s", v)
	}
	return d, nil
}

// Size reads a byte count: "1048576", "512M", "1G", "64K". Empty is def.
func Size(v string, def int64) (int64, error) {
	v = strings.ToUpper(strings.TrimSpace(v))
	if v == "" {
		return def, nil
	}
	unit := int64(1)
	switch {
	case strings.HasSuffix(v, "K"):
		unit, v = 1<<10, strings.TrimSuffix(v, "K")
	case strings.HasSuffix(v, "M"):
		unit, v = 1<<20, strings.TrimSuffix(v, "M")
	case strings.HasSuffix(v, "G"):
		unit, v = 1<<30, strings.TrimSuffix(v, "G")
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%q is not a size such as 512M", v)
	}
	return n * unit, nil
}
