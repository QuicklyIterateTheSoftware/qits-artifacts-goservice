package config

import (
	"strings"
	"testing"
	"time"
)

// setRequired sets the required settings.
func setRequired(t *testing.T) {
	t.Helper()
	for _, name := range Required {
		t.Setenv(name, "x")
	}
}

func TestLoadNamesEveryMissingSetting(t *testing.T) {
	for _, name := range Required {
		t.Setenv(name, "")
	}
	_, err := Load()
	if err == nil {
		t.Fatal("loaded without the required settings")
	}
	for _, name := range Required {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("the error does not name %s: %v", name, err)
		}
	}
}

func TestLoadDefaults(t *testing.T) {
	setRequired(t)
	for _, name := range []string{"QITS_ARTIFACTS_DATA_DIR", "QITS_HTTP_ADDR"} {
		t.Setenv(name, "")
	}
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.DataDir != "/data" || c.TempDir() != "/data/.tmp" || c.Addr != ":8080" || c.TLSAddr != ":443" {
		t.Errorf("defaults: %+v", c)
	}
	if c.Limits.Body != 2112<<20 || c.Limits.OCILayer != 2048<<20 || c.Limits.Maven != 512<<20 || c.Limits.NPMPublish != 32<<20 {
		t.Errorf("limits: %+v", c.Limits)
	}
	if c.UploadIdleTimeout != time.Minute || c.DownloadStallTimeout != time.Minute || !c.SeedRepositories || !c.Ingress.TLS || !c.Ingress.CORS {
		t.Errorf("defaults: %+v", c)
	}
	if len(c.Mirror.EvictionHuggingFacePins) != 0 {
		t.Errorf("default EvictionHuggingFacePins = %v, want empty", c.Mirror.EvictionHuggingFacePins)
	}
}

func TestLoadEvictionHuggingFacePins(t *testing.T) {
	setRequired(t)
	t.Setenv("QITS_MIRROR_EVICTION_HUGGINGFACE_PINS", "org/model-a@deadbeef, org/model-b@cafebabe ")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"org/model-a@deadbeef", "org/model-b@cafebabe"}
	if len(c.Mirror.EvictionHuggingFacePins) != len(want) ||
		c.Mirror.EvictionHuggingFacePins[0] != want[0] ||
		c.Mirror.EvictionHuggingFacePins[1] != want[1] {
		t.Errorf("EvictionHuggingFacePins = %v, want %v", c.Mirror.EvictionHuggingFacePins, want)
	}
}

// A setting the service does not read does not stop the start.
func TestLoadIgnoresUnknownSettings(t *testing.T) {
	setRequired(t)
	t.Setenv("QITS_ARTIFACTS_SOMETHING_ELSE", "registry-java")
	if _, err := Load(); err != nil {
		t.Fatalf("Load = %v; want no error", err)
	}
}

func TestLoadRefusesBadValues(t *testing.T) {
	for name, value := range map[string]string{
		"QITS_ARTIFACTS_DB_RETRY_DEADLINE": "soon",
		"QITS_ARTIFACTS_MAX_BODY_SIZE":     "1M",
		"QITS_INGRESS_TLS_ENABLED":         "maybe",
		"QITS_ARTIFACTS_GO_MAX_ZIP_SIZE":   "big",
	} {
		t.Run(name, func(t *testing.T) {
			setRequired(t)
			t.Setenv(name, value)
			if _, err := Load(); err == nil {
				t.Fatalf("%s=%s was accepted", name, value)
			}
		})
	}
}

func TestDurationAndSizeSpellings(t *testing.T) {
	for in, want := range map[string]time.Duration{"15s": 15 * time.Second, "15S": 15 * time.Second, "PT15S": 15 * time.Second, "PT1M": time.Minute, "P30D": 30 * 24 * time.Hour, "P7D": 7 * 24 * time.Hour, "": time.Hour} {
		if got, err := Duration(in, time.Hour); err != nil || got != want {
			t.Errorf("Duration(%q) = %v, %v", in, got, err)
		}
	}
	for in, want := range map[string]int64{"512M": 512 << 20, "1G": 1 << 30, "64k": 64 << 10, "4096": 4096, "": 7} {
		if got, err := Size(in, 7); err != nil || got != want {
			t.Errorf("Size(%q) = %v, %v", in, got, err)
		}
	}
}

func TestMavenUpstreamsFor(t *testing.T) {
	def := DefaultMirror()
	got := def.MavenUpstreamsFor("central")
	if len(got) != 2 || got[0] != "https://repo1.maven.org/maven2" || got[1] != defaultMavenCentralFallback {
		t.Fatalf("default central upstreams = %v", got)
	}
	if g := def.MavenUpstreamsFor("google"); len(g) != 1 || g[0] != "https://maven.google.com" {
		t.Fatalf("google upstreams = %v", g)
	}
	custom := DefaultMirror()
	custom.MavenUpstream = "http://127.0.0.1:9999"
	custom.MavenUpstreams = map[string]string{"central": "http://127.0.0.1:9999"}
	if c := custom.MavenUpstreamsFor("central"); len(c) != 1 || c[0] != "http://127.0.0.1:9999" {
		t.Fatalf("custom central upstreams = %v", c)
	}
}

func TestLoadOCITagListTTL(t *testing.T) {
	setRequired(t)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.Mirror.OCITagListTTL != time.Hour {
		t.Errorf("default OCITagListTTL = %v, want 1h", c.Mirror.OCITagListTTL)
	}
	t.Setenv("QITS_ARTIFACTS_OCI_MIRROR_TAGLIST_TTL", "15m")
	if c, err = Load(); err != nil {
		t.Fatal(err)
	}
	if c.Mirror.OCITagListTTL != 15*time.Minute {
		t.Errorf("OCITagListTTL = %v, want 15m", c.Mirror.OCITagListTTL)
	}
}

// The Go module prefix is the domain's unless it is set (qits-4823), and a
// value that could open the store to foreign modules stops the start.
func TestLoadGoModulePrefix(t *testing.T) {
	setRequired(t)
	t.Setenv("QITS_DOMAIN", "Other.example.")
	if c, err := Load(); err != nil || c.GoModulePrefix() != "qits.other.example" {
		t.Fatalf("unset: %q %v", c.GoModulePrefix(), err)
	}
	t.Setenv("QITS_GO_MODULE_PREFIX", "qits.example.org")
	if c, err := Load(); err != nil || c.GoModulePrefix() != "qits.example.org" || c.Domain != "other.example" {
		t.Fatalf("set: %q %q %v", c.GoModulePrefix(), c.Domain, err)
	}
	for _, bad := range []string{"", " ", "github.com", "golang.org", "example.org", "https://qits.example.org", "qits.example.org/", "qits.example.org/x",
		"qits", "qits.", "qits.org", "qits..org", "qits.example.org.", "qits.Example.org", "qits.example.org:443", "qits.example.org,github.com", "qits.*.org"} {
		t.Setenv("QITS_GO_MODULE_PREFIX", bad)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "QITS_GO_MODULE_PREFIX") {
			t.Errorf("%q: %v, want an error that names the setting", bad, err)
		}
	}
}
