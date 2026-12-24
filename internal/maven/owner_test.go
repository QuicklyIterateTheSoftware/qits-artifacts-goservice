package maven_test

import (
	"strconv"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/releaseorigin/ownertest"
)

// A coordinate belongs to the repository that released its newest version (qits-5196).
func TestAnotherRepositoryCannotPublishTheName(t *testing.T) {
	s := start(t, nil)
	path := func(name string, n int) string {
		group, artifact, _ := strings.Cut(name, ":")
		version := "2026.1224." + strconv.Itoa(n)
		return strings.ReplaceAll(group, ".", "/") + "/" + artifact + "/" + version + "/" + artifact + "-" + version + ".jar"
	}
	ownertest.Run(t, s.Env, ownertest.Kind{Type: "maven", Name: "eu.wohlben.qits:qits-id-core", Free: "eu.wohlben.qits:qits-other", Noun: "Maven package",
		Publish: func(name string, n int, bearer string) (int, string) {
			res, body := s.send("PUT", path(name, n), bearer, []byte(name+strconv.Itoa(n)))
			return res.StatusCode, body
		},
		Stored: func(name string, n int) bool { _, ok := s.onVolume(path(name, n)); return ok },
	})
}
