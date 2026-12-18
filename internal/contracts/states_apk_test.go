package contracts_test

import (
	"strings"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/apk"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/contracts/states"
)

// The apk states (internal/apk, qits-4176). The Java service had no apk
// store, so the state and its golden masters are this service's own:
// TestGoldenMasters records them under QITS_GOLDEN_UPDATE=true. The CLI
// (qits artifacts apk) reads listApkVersions and getApk.

const (
	stApk = "contract-apk"
	// The repository the apk store seeds.
	stRepoApk = apk.Repository
	// The newer of the two versions.
	stApkVersion = "2026.2.0"
	// The older of the two versions.
	stApkOlderVersion = "2026.1.0"
	// The version code of each version: the older one's, then the newer one's.
	stApkOlderVersionCode = "1"
	stApkVersionCode      = "2"
)

// stApkCertificate is the signing certificate's SHA-256, as keytool prints it.
var stApkCertificate = strings.TrimSuffix(strings.Repeat("0A:", 32), ":")

// fxApkBytes is the body of the recorded publish of a version that exists.
const fxApkBytes = "contract-apk 2026.2.0 again\n"

// fxApkContent is the package of a seeded contract-apk version.
func fxApkContent(version string) []byte {
	return []byte(stApk + " " + version)
}

func init() {
	stRegister("an apk with two versions", func() map[string]string {
		return map[string]string{"apk": stApk, "repository": stRepoApk, "version": stApkVersion}
	}, func(c *states.Context) error {
		return stAll(c,
			func(c *states.Context) error {
				return stPublishApk(c, stApkOlderVersion, stApkOlderVersionCode, stDaemonFirstTime)
			},
			func(c *states.Context) error {
				return stPublishApk(c, stApkVersion, stApkVersionCode, stDaemonSecondTime)
			},
		)
	})
}

// stPublishApk publishes one version of contract-apk as a CI run does, with
// the service's clock held at publishedAt.
func stPublishApk(c *states.Context, version, versionCode, publishedAt string) error {
	return stExpect(c, states.Request{
		Method:      "PUT",
		Path:        apk.Mount + "/" + stApk + "/" + version,
		ContentType: apk.ContentType,
		Header:      map[string]string{apk.HeaderVersionCode: versionCode, apk.HeaderCertificate: stApkCertificate},
		Body:        fxApkContent(version),
		At:          states.MustTime(publishedAt),
	}, 201)
}
