package gc

import (
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/contracts/states"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/settings"
)

// The provider state of the contract tests in which no pin source answers
// (internal/contracts, AGENTS.md "Contract states"). As in the Java suite,
// all five base URLs point at an address nothing listens on.
func init() {
	states.After("gc", "a registry whose pin sources do not answer", func(c *states.Context, _ map[string]string) error {
		For(c.Deps).Configure(func(s *settings.Settings) {
			for _, source := range []*settings.PinSource{&s.Deployments, &s.Maintenance, &s.Workspaces, &s.Projects, &s.System} {
				source.BaseURL = "http://localhost:1"
				source.Timeout = 2 * time.Second
			}
		})
		return nil
	})
}
