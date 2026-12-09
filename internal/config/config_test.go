package config

import (
	"strings"
	"testing"
	"time"
)

// setRequired sets the required settings, and switches the Java service
// off: a test that wants it on says so.
func setRequired(t *testing.T) {
	t.Helper()
	for _, name := range Required {
		t.Setenv(name, "x")
	}
	t.Setenv("QITS_ARTIFACTS_JAVA_ORIGIN", JavaOff)
	t.Setenv("QITS_ENVIRONMENT", "")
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
	if c.JavaOrigin != "" {
		t.Errorf("the upstream is on although it was switched off: %q", c.JavaOrigin)
	}
	if c.Limits.Body != 1088<<20 || c.Limits.Maven != 512<<20 || c.Limits.NPMPublish != 32<<20 {
		t.Errorf("limits: %+v", c.Limits)
	}
	if c.UploadIdleTimeout != time.Minute || c.DownloadStallTimeout != time.Minute || !c.SeedRepositories || !c.Ingress.TLS || !c.Ingress.CORS {
		t.Errorf("defaults: %+v", c)
	}
}

// The rule of the Java origin, as a table.
func TestJavaOrigin(t *testing.T) {
	for _, c := range []struct {
		setting, environment, want string
	}{
		// Not set: the Java service's wire alias in this environment.
		{"", "dev", "http://dev-qits-artifacts:8080"},
		{"", "prod", "http://prod-qits-artifacts:8080"},
		{"  ", "dev", "http://dev-qits-artifacts:8080"},
		// Off, in any case, with or without an environment.
		{"off", "dev", ""},
		{"off", "", ""},
		{"OFF", "dev", ""},
		{" Off ", "", ""},
		// A set origin wins over the environment. A trailing slash goes.
		{"https://registry-java.qits.platform.test", "dev", "https://registry-java.qits.platform.test"},
		{"https://registry-java.qits.platform.test/", "", "https://registry-java.qits.platform.test"},
		{"http://dev-qits-artifacts:8080", "prod", "http://dev-qits-artifacts:8080"},
		{"http://127.0.0.1:1234", "", "http://127.0.0.1:1234"},
	} {
		got, err := JavaOrigin(c.setting, c.environment)
		if err != nil || got != c.want {
			t.Errorf("JavaOrigin(%q, %q) = %q, %v; want %q", c.setting, c.environment, got, err, c.want)
		}
	}
	// Neither set: the service must not guess. The error names both settings.
	got, err := JavaOrigin("", "")
	if err == nil || got != "" {
		t.Fatalf(`JavaOrigin("", "") = %q, %v; want an error`, got, err)
	}
	for _, name := range []string{"QITS_ARTIFACTS_JAVA_ORIGIN", "QITS_ENVIRONMENT", `"off"`} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("the error does not name %s: %v", name, err)
		}
	}
	// Not an origin, and not "off".
	for _, bad := range []string{"registry-java", "dev-qits-artifacts:8080", "ftp://x", "on", "false", "none", "offline", "//x"} {
		for _, environment := range []string{"", "dev"} {
			got, err := JavaOrigin(bad, environment)
			if err == nil || got != "" || !strings.Contains(err.Error(), "QITS_ARTIFACTS_JAVA_ORIGIN") {
				t.Errorf("JavaOrigin(%q, %q) = %q, %v; want an error that names the setting", bad, environment, got, err)
			}
		}
	}
}

// Load reads the Java origin from the two settings.
func TestLoadJavaOrigin(t *testing.T) {
	for _, c := range []struct {
		name, setting, environment, want string
	}{
		{"the default from the environment name", "", "dev", "http://dev-qits-artifacts:8080"},
		{"off", "off", "dev", ""},
		{"off without an environment name", "off", "", ""},
		{"a set origin", "https://registry-java.qits.platform.test/", "dev", "https://registry-java.qits.platform.test"},
	} {
		t.Run(c.name, func(t *testing.T) {
			setRequired(t)
			t.Setenv("QITS_ARTIFACTS_JAVA_ORIGIN", c.setting)
			t.Setenv("QITS_ENVIRONMENT", c.environment)
			got, err := Load()
			if err != nil || got.JavaOrigin != c.want {
				t.Errorf("JavaOrigin = %q, %v; want %q", got.JavaOrigin, err, c.want)
			}
		})
	}
	t.Run("neither set", func(t *testing.T) {
		setRequired(t)
		t.Setenv("QITS_ARTIFACTS_JAVA_ORIGIN", "")
		t.Setenv("QITS_ENVIRONMENT", "")
		_, err := Load()
		if err == nil || !strings.Contains(err.Error(), "QITS_ARTIFACTS_JAVA_ORIGIN") || !strings.Contains(err.Error(), "QITS_ENVIRONMENT") {
			t.Errorf("Load = %v; want an error that names both settings", err)
		}
	})
}

func TestLoadRefusesBadValues(t *testing.T) {
	for name, value := range map[string]string{
		"QITS_ARTIFACTS_DB_RETRY_DEADLINE": "soon",
		"QITS_ARTIFACTS_MAX_BODY_SIZE":     "1M",
		"QITS_ARTIFACTS_JAVA_ORIGIN":       "registry-java",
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
