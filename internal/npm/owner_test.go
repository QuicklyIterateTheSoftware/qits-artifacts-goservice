package npm

import (
	"net/http"
	"strconv"
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/releaseorigin/ownertest"
)

// A package name belongs to the repository that released its newest version (qits-5196).
func TestAnotherRepositoryCannotPublishTheName(t *testing.T) {
	env := start(t, nil)
	agent := env.Idp.Agent(t)
	version := func(n int) string { return "2026.1224." + strconv.Itoa(n) }
	ownertest.Run(t, env, ownertest.Kind{Type: "npm", Name: "@qits/angular", Free: "@qits/other", Noun: "npm package",
		Publish: func(name string, n int, bearer string) (int, string) {
			// Not under latest: that tag never moves back, and the scenario publishes in parallel.
			res, body := env.Request(t, http.MethodPut, Mount+"/npm/"+name, bearer, doc(name, version(n)).tagged("main").String())
			return res.StatusCode, body
		},
		Stored: func(name string, n int) bool {
			pkg, _ := parsePackage(name)
			res, _ := env.Request(t, http.MethodGet, Mount+"/npm/"+name+"/-/"+pkg.tarballFile(version(n)), agent, "")
			return res.StatusCode == 200
		},
	})
}
