package npm

import (
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
)

// A Java service that is down, refuses, sends garbage or hangs does not
// break a package held here: the packument and its dist-tags answer from
// this store alone, within the short timeout. A package not held here is
// a 502, never a 404 (review S1).
func TestAJavaOutageKeepsLocalPackuments(t *testing.T) {
	java := testkit.NewFailingJava(t, nil)
	s := start(t, java, nil)
	c := newClient(t, s)
	c.mustPublish(doc("solo", "1.0.0"))
	for _, mode := range testkit.Outages {
		java.Set(mode)
		for _, path := range []string{"/npm/solo", "/npm/-/package/solo/dist-tags"} {
			s.Deps.Upstream.Resume()
			at := time.Now()
			if res, body := c.get(path); res.StatusCode != 200 || res.Header.Get(upstream.Header) != "unavailable" || res.Header.Get("Cache-Control") != "no-store" {
				t.Errorf("java %s: GET %s: %d %s", mode, path, res.StatusCode, body)
			}
			if took := time.Since(at); took > upstream.ShortTimeout+2*time.Second {
				t.Errorf("java %s: GET %s took %s", mode, path, took)
			}
		}
		s.Deps.Upstream.Resume()
		if res, _ := c.get("/npm/elsewhere"); res.StatusCode == 200 || res.StatusCode == 404 {
			t.Errorf("java %s: a package not held here: %d", mode, res.StatusCode)
		}
	}
}
