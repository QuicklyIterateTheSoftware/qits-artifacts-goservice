package contracts_test

import (
	"qits.wohlben.eu/qits-artifacts-goservice/internal/contracts/states"
)

// The daemon states.
//
// The Java class inserts the daemon rows directly, with fixed publish times.
// Here each version is published through PUT /artifacts/daemons/{daemon}/{version}
// with the same bytes, the older version first. The fixed publish times are
// a gap: the API stamps a publish with the time it arrives.

const (
	stDaemon = "contract-daemon"
	// The newer of the two versions.
	stDaemonVersion = "2026.2.0"
	// The older of the two versions.
	stDaemonOlderVersion = "2026.1.0"
	// Older than both. The GC keeps the newest two, so it condemns this one.
	stDaemonCondemnedVersion = "2026.0.1"
	// The version that the recorded publish into the empty daemon makes.
	stDaemonNewVersion = "2026.3.0"
	// The name under which `qits update` reads the releases of the CLI.
	stCliDaemon  = "qits-platform-access-cli"
	stCliVersion = "2100.1.0"
)

// fxDaemonBytes is the body of the recorded daemon publish.
const fxDaemonBytes = "contract-daemon 2026.3.0\n"

// fxDaemonContent is the binary of a seeded contract-daemon version. It has
// no newline at the end, as in the Java class.
func fxDaemonContent(version string) []byte {
	return []byte(stDaemon + " " + version)
}

// fxCliDaemonContent is the binary of the seeded CLI release.
func fxCliDaemonContent() []byte {
	return []byte(stCliDaemon + " " + stCliVersion + "\n")
}

func init() {
	stRegister("a daemon with two versions", func() map[string]string { return stDaemonParams(stDaemonVersion) }, stTwoDaemonVersions)

	stRegister("a daemon nothing has published", func() map[string]string { return stDaemonParams(stDaemonNewVersion) }, nil)

	stRegister("the qits CLI published as a daemon", func() map[string]string {
		return map[string]string{"daemon": stCliDaemon, "repository": stRepoDaemons, "version": stCliVersion}
	}, func(c *states.Context) error {
		return stPublishDaemon(c, stCliDaemon, stCliVersion, fxCliDaemonContent(), stDaemonFirstTime)
	})
}

func stDaemonParams(version string) map[string]string {
	return map[string]string{"daemon": stDaemon, "repository": stRepoDaemons, "version": version}
}

// The fixed publish times of the Java class. They are far in the future, so
// no recording moves with the day the test runs, and the GC never takes a
// version for older than its grace window.
const (
	stDaemonFirstTime  = "2100-01-01T00:00:00Z"
	stDaemonSecondTime = "2100-01-01T00:01:00Z"
	// The condemned version is old: the GC does not count it as read inside the window.
	stDaemonCondemnedTime = "2020-01-01T00:00:00Z"
)

// stPublishDaemon publishes one daemon binary as a CI run does, with the
// service's clock held at publishedAt.
func stPublishDaemon(c *states.Context, daemon, version string, binary []byte, publishedAt string) error {
	return stExpect(c, states.Request{
		Method:      "PUT",
		Path:        "/artifacts/daemons/" + daemon + "/" + version,
		ContentType: "application/octet-stream",
		Body:        binary,
		At:          states.MustTime(publishedAt),
	}, 201)
}

// stContractDaemon publishes one version of contract-daemon.
func stContractDaemon(c *states.Context, version, publishedAt string) error {
	return stPublishDaemon(c, stDaemon, version, fxDaemonContent(version), publishedAt)
}

// stTwoDaemonVersions publishes 2026.1.0 and, a minute later, 2026.2.0 of
// contract-daemon.
func stTwoDaemonVersions(c *states.Context) error {
	if err := stContractDaemon(c, stDaemonOlderVersion, stDaemonFirstTime); err != nil {
		return err
	}
	return stContractDaemon(c, stDaemonVersion, stDaemonSecondTime)
}
