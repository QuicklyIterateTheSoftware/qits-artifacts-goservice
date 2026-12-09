package maven_test

import (
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
)

// A Java service that is down, refuses, sends garbage or hangs does not
// break what is held here: maven-metadata.xml and its checksum answer from
// this store alone, within the short timeout. A release publish that must
// ask Java fails closed, fast, with a clear body (review S1).
func TestAJavaOutageKeepsLocalMetadata(t *testing.T) {
	java := testkit.NewFailingJava(t, nil)
	s := start(t, java, nil)
	s.mustPut("eu/x/a/1.0/a-1.0.pom", pom("eu.x", "a", "1.0"))
	s.mustPut("eu/x/a/1.0/a-1.0.jar", "jar-bytes")
	for i, mode := range testkit.Outages {
		java.Set(mode)
		s.Deps.Upstream.Resume()
		timed := func(what string, f func()) {
			at := time.Now()
			f()
			if took := time.Since(at); took > upstream.ShortTimeout+2*time.Second {
				t.Errorf("java %s: %s took %s", mode, what, took)
			}
		}
		timed("metadata", func() {
			res, body := s.get("eu/x/a/maven-metadata.xml")
			if res.StatusCode != 200 || !strings.Contains(body, "<version>1.0</version>") || res.Header.Get(upstream.Header) != "unavailable" || res.Header.Get("Cache-Control") != "no-store" {
				t.Errorf("java %s: metadata: %d %q", mode, res.StatusCode, body)
			}
		})
		timed("metadata checksum", func() {
			if res, body := s.get("eu/x/a/maven-metadata.xml.sha1"); res.StatusCode != 200 || len(body) != 40 {
				t.Errorf("java %s: metadata sha1: %d %q", mode, res.StatusCode, body)
			}
		})
		// Nothing here: "could not ask" is neither "not there" nor a document.
		if res, _ := s.get("eu/x/other/maven-metadata.xml"); res.StatusCode == 200 || res.StatusCode == 404 {
			t.Errorf("java %s: metadata of nothing local: %d", mode, res.StatusCode)
		}
		s.Deps.Upstream.Resume()
		v := "2." + string(rune('0'+i))
		timed("publish", func() {
			res, body := s.put("eu/x/a/"+v+"/a-"+v+".jar", "new")
			if res.StatusCode != 502 || !strings.Contains(body, "cannot tell whether") {
				t.Errorf("java %s: publish of a new version: %d %q", mode, res.StatusCode, body)
			}
		})
	}
}
