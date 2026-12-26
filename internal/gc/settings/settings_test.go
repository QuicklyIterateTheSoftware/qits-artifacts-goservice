package settings

import (
	"strings"
	"testing"
	"time"
)

func TestISO(t *testing.T) {
	for d, want := range map[time.Duration]string{
		0: "P0D", 6 * time.Hour: "PT6H", 24 * time.Hour: "P1D", 30 * 24 * time.Hour: "P30D",
		36 * time.Hour: "PT36H", 90 * time.Minute: "PT1H30M", 10 * time.Second: "PT10S", 500 * time.Millisecond: "PT0.5S",
	} {
		if got := ISO(d); got != want {
			t.Errorf("ISO(%v) = %q, want %q", d, got, want)
		}
	}
}

func TestParseISO(t *testing.T) {
	for text, want := range map[string]time.Duration{
		"P0D": 0, "P30D": 30 * 24 * time.Hour, "PT6H": 6 * time.Hour, "PT10S": 10 * time.Second,
		"P1DT12H": 36 * time.Hour, "PT0.5S": 500 * time.Millisecond, "pt6h": 6 * time.Hour, "6h": 6 * time.Hour,
	} {
		got, err := ParseISO(text)
		if err != nil || got != want {
			t.Errorf("ParseISO(%q) = %v, %v; want %v", text, got, err, want)
		}
	}
	for _, text := range []string{"", "P", "PT", "6", "P6H", "PT6D", "-PT6H", "P1.5D", "cache"} {
		if _, err := ParseISO(text); err == nil {
			t.Errorf("ParseISO(%q): want an error", text)
		}
	}
}

func TestDefaultsAndEnv(t *testing.T) {
	s := Defaults("example.test")
	if s.Grace != 6*time.Hour || s.Deployments.BaseURL != "https://deployments.qits.example.test/deployments/api" || len(s.Types) != 11 {
		t.Fatalf("defaults: %+v", s)
	}
	// qits-4786: qits-system's runner image pins.
	if s.System.BaseURL != "https://system.qits.example.test/system/api" || s.System.Timeout != DefaultPinTimeout {
		t.Fatalf("system default: %+v", s.System)
	}
	if w, err := s.RequireWindow("oci-images"); err != nil || w != 0 {
		t.Fatalf("window: %v %v", w, err)
	}
	if _, err := s.RequireWindow("ci-videos"); err == nil || err.Error() != "no window configured for ci-videos; set qits.artifacts.gc.type.ci-videos.window to an ISO-8601 duration such as P30D" {
		t.Fatalf("excluded window: %v", err)
	}
	if _, err := s.Of("cargo"); err == nil || err.Error() != "no garbage collection policy configured for cargo; set qits.artifacts.gc.type.cargo.strategy (own or excluded)" {
		t.Fatalf("unknown type: %v", err)
	}
	t.Setenv("QITS_ARTIFACTS_GC_TYPE_OCI_IMAGES_WINDOW", "P30D")
	t.Setenv("QITS_ARTIFACTS_GC_TYPE_DOCS_STRATEGY", "excluded")
	t.Setenv("QITS_ARTIFACTS_GC_BLOB_GRACE_PERIOD", "PT1H")
	t.Setenv("QITS_ARTIFACTS_GC_PINS_CD_BASE_URL", "http://localhost:1/deployments/api/")
	t.Setenv("QITS_ARTIFACTS_GC_PINS_PROJECTS_TIMEOUT", "PT2S")
	t.Setenv("QITS_ARTIFACTS_GC_PINS_SYSTEM_BASE_URL", "http://localhost:1/system/api/")
	t.Setenv("QITS_ARTIFACTS_GC_PINS_SYSTEM_TIMEOUT", "PT3S")
	s, err := FromEnv("example.test", "qits.example.org")
	if err != nil {
		t.Fatal(err)
	}
	if *s.Types["oci-images"].Window != 30*24*time.Hour || s.Types["docs"].Strategy != Excluded || s.Grace != time.Hour ||
		s.Deployments.BaseURL != "http://localhost:1/deployments/api" || s.Projects.Timeout != 2*time.Second ||
		s.System.BaseURL != "http://localhost:1/system/api" || s.System.Timeout != 3*time.Second ||
		s.GoModulePrefix != "qits.example.org" {
		t.Fatalf("env: %+v", s)
	}
	// ci-baselines has its own rule: it can be switched off, not put on the engine.
	if s.Types["ci-baselines"].Strategy != Pinned {
		t.Fatalf("ci-baselines: %+v", s.Types["ci-baselines"])
	}
	for value, want := range map[string]Policy{"excluded": Excluded, "Pinned": Pinned} {
		t.Setenv("QITS_ARTIFACTS_GC_TYPE_CI_BASELINES_STRATEGY", value)
		if s, err := FromEnv("example.test", "x"); err != nil || s.Types["ci-baselines"].Strategy != want {
			t.Fatalf("ci-baselines %s: %+v %v", value, s.Types["ci-baselines"], err)
		}
	}
	t.Setenv("QITS_ARTIFACTS_GC_TYPE_CI_BASELINES_STRATEGY", "own")
	if _, err := FromEnv("example.test", "x"); err == nil || !strings.Contains(err.Error(), `"own" is not pinned or excluded`) {
		t.Fatalf("ci-baselines own: %v", err)
	}
	t.Setenv("QITS_ARTIFACTS_GC_TYPE_CI_BASELINES_STRATEGY", "")
	t.Setenv("QITS_ARTIFACTS_GC_TYPE_DOCS_STRATEGY", "cache")
	if _, err := FromEnv("example.test", "qits.example.org"); err == nil {
		t.Fatal("strategy cache: want an error")
	}
}
