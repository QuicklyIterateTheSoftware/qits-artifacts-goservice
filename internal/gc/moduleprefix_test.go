package gc

import (
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/config"
)

// The SBOM rule looks for a Go SBOM's module under the store's module prefix
// (qits-4823): under another one it would take every module for deleted.
func TestTheSettingsTakeTheModulePrefix(t *testing.T) {
	for prefix, want := range map[string]string{"": "qits.example.test", "qits.example.org": "qits.example.org"} {
		g := For(&app.Deps{Config: config.Config{Domain: "example.test", GoPrefix: prefix}})
		if g.invalid != nil || g.settings.GoModulePrefix != want {
			t.Errorf("prefix %q: %q %v, want %q", prefix, g.settings.GoModulePrefix, g.invalid, want)
		}
	}
}
