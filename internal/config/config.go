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
	// 1 GiB (the OCI layer cap) plus 64 MiB. A longer request gets a bare 413.
	BodyCeiling = 1088 << 20
	MiB         = 1 << 20
	// DefaultIdle is the upload idle timeout and the download stall timeout.
	DefaultIdle = time.Minute
	// DefaultTempMaxAge is the age at which a leftover temp file is removed.
	DefaultTempMaxAge = 24 * time.Hour
)

// Limits are the per-family upload caps, in bytes.
type Limits struct {
	Body        int64 // QITS_ARTIFACTS_MAX_BODY_SIZE
	OCILayer    int64 // QITS_ARTIFACTS_OCI_MAX_LAYER_SIZE
	OCIManifest int64 // QITS_ARTIFACTS_OCI_MAX_MANIFEST_SIZE
	NPMPublish  int64 // QITS_ARTIFACTS_NPM_MAX_PUBLISH_SIZE
	Maven       int64 // QITS_ARTIFACTS_MAVEN_MAX_ARTIFACT_SIZE
	GoZip       int64 // QITS_ARTIFACTS_GO_MAX_ZIP_SIZE
	Daemon      int64 // QITS_ARTIFACTS_DAEMON_MAX_BINARY_SIZE
	Docs        int64 // QITS_ARTIFACTS_DOCS_MAX_BUNDLE_SIZE: the unpacked bytes of one docs bundle
	SBOM        int64 // QITS_ARTIFACTS_SBOM_MAX_SIZE
}

// DefaultLimits are the Java service's values.
func DefaultLimits() Limits {
	return Limits{
		Body:        BodyCeiling,
		OCILayer:    1024 * MiB,
		OCIManifest: 4 * MiB,
		NPMPublish:  32 * MiB,
		Maven:       512 * MiB,
		GoZip:       500 * MiB,
		Daemon:      256 * MiB,
		Docs:        1024 * MiB,
		SBOM:        16 * MiB,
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
	// the login redirect and the Go module prefix qits.<domain>.
	Domain string
	// DataDir is the volume (QITS_ARTIFACTS_DATA_DIR, default /data).
	DataDir string
	// JavaOrigin is the Java service to copy from on a local miss. Empty: no
	// upstream; this service is the only artifacts service.
	//
	// QITS_ARTIFACTS_JAVA_ORIGIN sets it: an origin, or "off". Not set, it
	// is the Java service's wire alias on the private overlay,
	// http://<QITS_ENVIRONMENT>-qits-artifacts:8080: the migration is on
	// until someone switches it off.
	JavaOrigin string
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
	}
	var err error
	if c.JavaOrigin, err = JavaOrigin(text("QITS_ARTIFACTS_JAVA_ORIGIN", ""), text("QITS_ENVIRONMENT", "")); err != nil {
		return Config{}, err
	}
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
	c.DBRetryDeadline = dur("QITS_ARTIFACTS_DB_RETRY_DEADLINE", 15*time.Second)
	c.UploadIdleTimeout = dur("QITS_ARTIFACTS_UPLOAD_IDLE_TIMEOUT", DefaultIdle)
	c.DownloadStallTimeout = dur("QITS_ARTIFACTS_DOWNLOAD_STALL_TIMEOUT", DefaultIdle)
	c.TempMaxAge = dur("QITS_ARTIFACTS_TEMP_MAX_AGE", DefaultTempMaxAge)
	c.SeedRepositories = flag("QITS_ARTIFACTS_STARTUP_SEED_ENABLED", true)
	c.Ingress.TLS = flag("QITS_INGRESS_TLS_ENABLED", true)
	c.Ingress.CORS = flag("QITS_INGRESS_CORS_ENABLED", true)
	c.Limits.Body = size("QITS_ARTIFACTS_MAX_BODY_SIZE", c.Limits.Body)
	c.Limits.OCILayer = size("QITS_ARTIFACTS_OCI_MAX_LAYER_SIZE", c.Limits.OCILayer)
	c.Limits.OCIManifest = size("QITS_ARTIFACTS_OCI_MAX_MANIFEST_SIZE", c.Limits.OCIManifest)
	c.Limits.NPMPublish = size("QITS_ARTIFACTS_NPM_MAX_PUBLISH_SIZE", c.Limits.NPMPublish)
	c.Limits.Maven = size("QITS_ARTIFACTS_MAVEN_MAX_ARTIFACT_SIZE", c.Limits.Maven)
	c.Limits.GoZip = size("QITS_ARTIFACTS_GO_MAX_ZIP_SIZE", c.Limits.GoZip)
	c.Limits.Daemon = size("QITS_ARTIFACTS_DAEMON_MAX_BINARY_SIZE", c.Limits.Daemon)
	c.Limits.Docs = size("QITS_ARTIFACTS_DOCS_MAX_BUNDLE_SIZE", c.Limits.Docs)
	c.Limits.SBOM = size("QITS_ARTIFACTS_SBOM_MAX_SIZE", c.Limits.SBOM)
	if err != nil {
		return Config{}, err
	}
	if c.Limits.Body < 64*MiB {
		return Config{}, fmt.Errorf("config: QITS_ARTIFACTS_MAX_BODY_SIZE must be at least 64M")
	}
	return c, nil
}

// JavaOff is the value of QITS_ARTIFACTS_JAVA_ORIGIN that switches the copy
// from the Java service off.
const JavaOff = "off"

// JavaOrigin resolves the Java origin from the setting and the environment
// name. "off": none. Not set: the Java service's wire alias in this
// environment. Not set and no environment name: an error, because the
// service must not guess whether the migration is on.
func JavaOrigin(setting, environment string) (string, error) {
	setting = strings.TrimRight(strings.TrimSpace(setting), "/")
	switch {
	case strings.EqualFold(setting, JavaOff):
		return "", nil
	case setting == "" && environment == "":
		return "", fmt.Errorf("config: set QITS_ARTIFACTS_JAVA_ORIGIN (an origin, or %q), or QITS_ENVIRONMENT for the default http://<environment>-qits-artifacts:8080", JavaOff)
	case setting == "":
		return "http://" + environment + "-qits-artifacts:8080", nil
	case !strings.HasPrefix(setting, "https://") && !strings.HasPrefix(setting, "http://"):
		return "", fmt.Errorf("config: QITS_ARTIFACTS_JAVA_ORIGIN must be an http(s) origin or %q", JavaOff)
	}
	return setting, nil
}

func text(name, def string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}
	return def
}

// Duration reads "15s", and the Java spellings "15S" and "PT15S". Empty is def.
func Duration(v string, def time.Duration) (time.Duration, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return def, nil
	}
	v = strings.ToLower(strings.TrimPrefix(strings.ToUpper(v), "PT"))
	d, err := time.ParseDuration(v)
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
