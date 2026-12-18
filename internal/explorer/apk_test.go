package explorer_test

import (
	"fmt"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/apk"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/explorer"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

// listApks and listApkVersions (qits-4176): by name, newest first, the
// same bytes of two versions counted once.
func TestApks(t *testing.T) {
	env := testkit.Start(t, testkit.Options{Families: []app.Family{repositories.Family(), apk.Family(), explorer.Family()}})
	cert := strings.Repeat("AB:", 31) + "AB"
	publish := func(name, version, code, content string) {
		t.Helper()
		put(t, env, "PUT", apk.Mount+"/"+name+"/"+version, apk.ContentType, []byte(content),
			map[string]string{apk.HeaderVersionCode: code, apk.HeaderCertificate: cert})
	}
	want(t, env, api+"apk/apks", `{"apks":[]}`)
	want(t, env, api+"apk/apks/none/versions", `{"versions":[]}`)

	publish("qits-landing-kotlinapp", "2026.1.1", "1", "the same apk")
	publish("qits-landing-kotlinapp", "2026.1.2", "2", "the same apk")
	publish("another", "0.1", "5", "other")
	stored := strings.Repeat("ab", 32)
	want(t, env, api+"apk/apks", fmt.Sprintf(`{"apks":[`+
		`{"name":"another","versionCount":1,"latestVersion":"0.1","latestVersionCode":5,"latestPublishedAt":"T","sizeBytes":%d},`+
		`{"name":"qits-landing-kotlinapp","versionCount":2,"latestVersion":"2026.1.2","latestVersionCode":2,"latestPublishedAt":"T","sizeBytes":%d}]}`,
		len("other"), len("the same apk")))
	digest := sha([]byte("the same apk"))
	want(t, env, api+"apk/apks/qits-landing-kotlinapp/versions", fmt.Sprintf(`{"versions":[`+
		`{"version":"2026.1.2","versionCode":2,"digest":"sha256:%s","sizeBytes":12,"certificateSha256":"%s","publishedAt":"T","accessedAt":null},`+
		`{"version":"2026.1.1","versionCode":1,"digest":"sha256:%s","sizeBytes":12,"certificateSha256":"%s","publishedAt":"T","accessedAt":null}]}`,
		digest, stored, digest, stored))

	for path, body := range map[string]string{
		"nope/apks":            `{"message":"No such artifacts repository: nope"}`,
		"nope/apks/x/versions": `{"message":"No such artifacts repository: nope"}`,
		"daemons/apks":         `{"message":"Repository 'daemons' is daemon-binaries, not apk-packages"}`,
	} {
		if status, got := get(t, env, api+path); status == 200 || got != body {
			t.Errorf("GET %s: %d %s, want %s", path, status, got, body)
		}
	}
	for _, bearer := range []string{"", env.Idp.Mint(t, []string{"qits:user"}, nil)} {
		if res, _ := env.Request(t, "GET", api+"apk/apks", bearer, ""); res.StatusCode != 401 && res.StatusCode != 403 {
			t.Errorf("a read without a read role: %d", res.StatusCode)
		}
	}
}
