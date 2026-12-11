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
	if c.Limits.Body != 1088<<20 || c.Limits.Maven != 512<<20 || c.Limits.NPMPublish != 32<<20 {
		t.Errorf("limits: %+v", c.Limits)
	}
	if c.UploadIdleTimeout != time.Minute || c.DownloadStallTimeout != time.Minute || !c.SeedRepositories || !c.Ingress.TLS || !c.Ingress.CORS {
		t.Errorf("defaults: %+v", c)
	}
}

// A setting the service no longer reads, such as the retired
// QITS_ARTIFACTS_JAVA_ORIGIN, does not stop the start.
func TestLoadIgnoresUnknownSettings(t *testing.T) {
	setRequired(t)
	t.Setenv("QITS_ARTIFACTS_JAVA_ORIGIN", "off")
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
	for in, want := range map[string]time.Duration{"15s": 15 * time.Second, "15S": 15 * time.Second, "PT15S": 15 * time.Second, "PT1M": time.Minute, "": time.Hour} {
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
