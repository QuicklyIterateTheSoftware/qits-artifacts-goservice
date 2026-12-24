package releaseorigin

import (
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/contracts/states"
)

// The provider states of the contract tests that need release origins
// (internal/contracts, AGENTS.md "Contract states"). No API writes an
// origin, so these steps record them as the listener does, after the
// default set-up of each state. The values are the Java suite's
// (ProviderStates.aReleaseOrigin, anApplicationWithPublishedArtifacts).
func init() {
	// Two releases of one docker package: the older named only its
	// repository, the newer came from a release request. Recorded in that
	// order, so the newer is listed first.
	states.After("releaseorigin", "a release origin recorded for a version", func(c *states.Context, _ map[string]string) error {
		const pkg, repository, project = "qits/qits-contract-origin", "qits-contract-origin-service", "qits"
		request := "qits-contract-origin-service-rr-12"
		older, _ := normalise("docker", pkg, "2026.1205.120000", "", repository, project)
		newer, _ := normalise("docker", pkg, "2026.1206.120000", request, repository, project)
		if err := Record(c.Ctx, c.Deps, older); err != nil {
			return err
		}
		time.Sleep(5 * time.Millisecond) // two recording times, as in the Java suite
		return Record(c.Ctx, c.Deps, newer)
	})
	// A retired application's packages, each with the release record that
	// names its repository and project as the publisher: what the purge goes by.
	states.After("releaseorigin", "an application with published artifacts", func(c *states.Context, _ map[string]string) error {
		const repository, project = "contract-application-service", "qits"
		docs, _ := normalise("docs", "@contracts/contract-application", "2100.1.0", "", repository, project)
		maven, _ := normalise("maven", "eu.wohlben.qits:contract-application-golden-masters", "2100.1.0", "", repository, project)
		if err := Record(c.Ctx, c.Deps, docs); err != nil {
			return err
		}
		return Record(c.Ctx, c.Deps, maven)
	})
}
