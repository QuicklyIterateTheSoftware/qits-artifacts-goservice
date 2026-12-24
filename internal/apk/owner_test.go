package apk

import (
	"strconv"
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/releaseorigin/ownertest"
)

// An apk's name belongs to the repository that released its newest version (qits-5196).
func TestAnotherRepositoryCannotPublishTheName(t *testing.T) {
	env := start(t, nil, nil)
	agent := env.Idp.Agent(t)
	path := func(name string, n int) string { return "/" + name + "/2026.1224." + strconv.Itoa(n) }
	ownertest.Run(t, env, ownertest.Kind{Type: "apk", Name: "qits-landing-kotlinapp", Free: "qits-other-kotlinapp", Noun: "apk",
		Publish: func(name string, n int, bearer string) (int, string) {
			res, body := put(t, env, path(name, n), bearer, []byte(name+strconv.Itoa(n)), strconv.Itoa(n), certHex, false)
			return res.StatusCode, body
		},
		Stored: func(name string, n int) bool {
			res, _ := get(t, env, "GET", path(name, n), agent)
			return res.StatusCode == 200
		},
	})
}
