package contracts_test

import (
	"strings"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/contracts/states"
)

// The store, GC and explorer states. They seed nothing of their own: they
// combine the set-ups of the other families.

// fxGcPins is the pin document that qits-orchestrator supplies to the plan
// and the sweep: one member per pin source, each in the shape of its
// source. No pin names the contract daemon. No set-up sends it; it is the
// body of the recorded GC calls.
const fxGcPins = "{\"pins\":{" +
	"\"deployments\":{\"pins\":[{\"applicationName\":\"qits-artifacts\",\"shas\":[\"aaaa\",\"bbbb\"]}]}," +
	"\"ciDaemon\":{\"daemonName\":\"qits-ci-daemon\",\"daemonVersion\":\"2026.805.1\"," +
	"\"previousDaemonVersion\":\"\",\"source\":\"adopted\"}," +
	"\"dependencies\":{\"generatedAt\":\"2026-09-04T20:00:00Z\"," +
	"\"repositories\":[{\"name\":\"qits-githost-service\",\"status\":\"OK\"}]," +
	"\"pins\":[{\"ecosystem\":\"maven\",\"name\":\"eu.wohlben.qits:qits-blobstore\"," +
	"\"version\":\"2026.903.85122\",\"repository\":\"qits-githost-service\"," +
	"\"manifestPath\":\"pom.xml\"}]}," +
	"\"workspaceLaunches\":{\"generatedAt\":\"2026-09-05T06:00:00Z\"," +
	"\"pins\":[{\"image\":\"qits/workspace\",\"version\":\"2026.903.120000\",\"launches\":\"workspace\"}]}," +
	"\"projectLaunches\":{\"generatedAt\":\"2026-09-05T06:00:00Z\"," +
	"\"pins\":[{\"image\":\"qits/project-agent\",\"version\":\"2026.903.090000\",\"launches\":\"agent\"}]}" +
	"}}"

// fxGcPinsUnfileable is fxGcPins with the one dependency pin in an
// ecosystem the store has no repository for. The sweep refuses the whole run.
var fxGcPinsUnfileable = strings.ReplaceAll(fxGcPins, "\"ecosystem\":\"maven\"", "\"ecosystem\":\"cargo\"")

const (
	stGapTwoDaemonTimes = "publish times: contract-daemon 2026.1.0 at 2100-01-01T00:00:00Z, 2026.2.0 at 2100-01-01T00:01:00Z"
)

func init() {
	stRegister("a registry store with content", stNoParams, func(c *states.Context) error {
		return stAll(c, stContractDocsSite, stContractSbom, stTwoDaemonVersions)
	})
	states.NeedsFamily("a registry store with content", "daemons", stGapTwoDaemonTimes)

	stRegister("a registry with unpinned identities", stNoParams, stTwoDaemonVersions)
	states.NeedsFamily("a registry with unpinned identities", "daemons", stGapTwoDaemonTimes)

	stRegister("a registry whose pin sources do not answer", stNoParams, stTwoDaemonVersions)
	states.NeedsFamily("a registry whose pin sources do not answer", "daemons", stGapTwoDaemonTimes)
	states.NeedsFamily("a registry whose pin sources do not answer", "gc",
		"the test service must have pin source URLs that do not answer (Java: all five at localhost:1)")

	stRegister("a repository with unpinned identities", func() map[string]string {
		return map[string]string{"daemon": stDaemon, "repository": stRepoDaemons}
	}, func(c *states.Context) error {
		// The third, oldest version is the one the GC condemns. It is
		// published first here, so the publish order is the version order.
		if err := stContractDaemon(c, stDaemonCondemnedVersion); err != nil {
			return err
		}
		return stTwoDaemonVersions(c)
	})
	states.NeedsFamily("a repository with unpinned identities", "daemons",
		stGapTwoDaemonTimes+", 2026.0.1 at 2020-01-01T00:00:00Z (in the past, so the GC does not count it as read inside the window)")

	// A sweep that gets fxGcPinsUnfileable refuses before it reads the store.
	stRegister("a registry handed a pin it cannot file", stNoParams, nil)

	stRegister("a store holding one artifact of every kind", stExplorerParams, func(c *states.Context) error {
		return stAll(c, stContractImage, stContractNpmPackage, stContractMavenPom,
			func(c *states.Context) error { return stContractDaemon(c, stDaemonVersion) },
			stContractDocsSite)
	})
	states.NeedsFamily("a store holding one artifact of every kind", "daemons",
		"publish time: contract-daemon 2026.2.0 at 2100-01-01T00:00:00Z")

	stRegister("a store with nothing published", stExplorerParams, nil)
}

// stExplorerParams names the repository of each listing, and the contract
// name that each listing is filtered to.
func stExplorerParams() map[string]string {
	return map[string]string{
		"daemon":                stDaemon,
		"daemonsRepository":     stRepoDaemons,
		"docsRepository":        stRepoDocs,
		"docsSite":              stDocsSite,
		"image":                 stImage,
		"imagesRepository":      stRepoImages,
		"mavenPackage":          stMavenGroup + ":" + stMavenArtifact,
		"mavenRepository":       stRepoMaven,
		"npmPackage":            stNpmPackage,
		"npmRepository":         stRepoNpm,
		"packageName":           stMavenGroup + ":" + stMavenArtifact,
		"packageType":           stSbomType,
		"screenshotsRepository": stRepoScreenshots,
	}
}
