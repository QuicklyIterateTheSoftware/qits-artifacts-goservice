package server_test

import (
	"net/http"
	"strings"
	"testing"
)

// A path with a NUL byte or bytes that are not UTF-8 is refused with 400
// on every route, never a 500 (review L7).
func TestAPathWithNulOrBadUTF8IsRefused(t *testing.T) {
	env := start(t)
	tok := env.Idp.Agent(t)
	bad := []string{"%00", "a%00b", "%ff", "%c0%af"}
	templates := []string{
		"/artifacts/maven/maven/g/a/1/X", "/artifacts/maven/maven/X/a/1/a-1.pom",
		"/artifacts/npm/npm/X", "/artifacts/go/go/X/@v/list", "/v2/qits/X/tags/list",
		"/artifacts/docs/docs/X", "/artifacts/daemons/X/1", "/artifacts/sboms/maven/X",
		"/artifacts/content-hashes/npm/X/-/newest", "/artifacts/api/repositories/ci-screenshots/blobs/X",
		"/artifacts/api/repositories/npm/packages/X/versions", "/artifacts/api/repositories/maven/maven-packages/X/versions",
	}
	for _, tpl := range templates {
		for _, e := range bad {
			target := env.URL + strings.ReplaceAll(tpl, "X", e)
			req, err := http.NewRequest("GET", target, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+tok)
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if res.StatusCode != http.StatusBadRequest {
				t.Errorf("GET %s: %d, want 400", target, res.StatusCode)
			}
		}
	}
}
