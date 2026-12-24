package contracts_test

import (
	"qits.wohlben.eu/qits-artifacts-goservice/internal/contracts/states"
)

// The release-origin state and the purge state.
//
// A release origin is a row that the service writes when it hears a
// SoftwareRelease event. No HTTP API writes one, so these rows are a gap
// that internal/releaseorigin closes.

const (
	// The package of the release-origin state: two versions, the newer from
	// a release request, the older from a release that named its repository only.
	stOriginType         = "docker"
	stOriginPackage      = "qits/qits-contract-origin"
	stOriginVersion      = "2026.1206.120000"
	stOriginOlderVersion = "2026.1205.120000"
	stOriginRepository   = "qits-contract-origin-service"
	stOriginRequest      = "qits-contract-origin-service-rr-12"

	// The retired application of the purge state and its one repository.
	// Its packages: the docs site @contracts/<application> and the Maven
	// coordinate eu.wohlben.qits:<application>-golden-masters.
	stPurgeApplication = "contract-application"
	stPurgeRepository  = stPurgeApplication + "-service"
	stPurgeProject     = "qits"
	stPurgeSite        = "@contracts/" + stPurgeApplication
	stPurgeArtifact    = stPurgeApplication + "-golden-masters"

	// fxPurgeBody is the body of the recorded purge call. No set-up sends it.
	fxPurgeBody = "{\"project\":\"" + stPurgeProject + "\",\"repositories\":[\"" + stPurgeRepository + "\"]}"
)

func init() {
	stRegister("a release origin recorded for a version", func() map[string]string {
		return map[string]string{"packageType": stOriginType, "packageName": stOriginPackage, "version": stOriginVersion}
	}, nil)
	states.NeedsFamily("a release origin recorded for a version", "releaseorigin",
		"two rows of docker "+stOriginPackage+", in this order: "+stOriginOlderVersion+" (repository "+stOriginRepository+
			", no request), then "+stOriginVersion+" (request "+stOriginRequest+", repository "+stOriginRepository+")")

	stRegister("an application with published artifacts", func() map[string]string {
		return map[string]string{"application": stPurgeApplication, "project": stPurgeProject, "repository": stPurgeRepository}
	}, func(c *states.Context) error {
		if err := stPublishDocs(c, stPurgeSite, stDocsVersion, fxDocsBundle, map[string]string{stBranchKey: stDocsBranch}); err != nil {
			return err
		}
		return stDeployMavenPom(c, stPurgeArtifact, stMavenVersion)
	})
	states.NeedsFamily("an application with published artifacts", "releaseorigin",
		"two rows with repository "+stPurgeRepository+" of project "+stPurgeProject+" and no request: docs "+stPurgeSite+" "+stDocsVersion+
			", maven "+stMavenGroup+":"+stPurgeArtifact+" "+stMavenVersion+" (the purge removes a version only when its recorded publisher and its project are named)")
}
