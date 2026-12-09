package oci

import (
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/crane"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
)

// A Java service that is down, refuses, sends garbage or hangs does not
// break an image held here: the tag list answers from this store alone,
// within the short timeout, and a push is not slowed by a pause of Java
// checks. A name not held here is a 502, never an empty list (review S1).
func TestAJavaOutageKeepsLocalTags(t *testing.T) {
	java := testkit.NewFailingJava(t, nil)
	env, _ := start(t, java, nil)
	ci, agent := env.Idp.CIRun(t), env.Idp.Agent(t)
	host := hostOf(env.URL)
	mustPush(t, image(t, layer(t, 2048)), host+"/qits/app:1", as(ci))
	for i, mode := range testkit.Outages {
		java.Set(mode)
		env.Deps.Upstream.Resume()
		at := time.Now()
		res, body := do(t, "GET", env.URL+"/v2/qits/app/tags/list", agent, nil)
		if res.StatusCode != 200 || !strings.Contains(body, `"1"`) || res.Header.Get(upstream.Header) != "unavailable" || res.Header.Get("Cache-Control") != "no-store" {
			t.Errorf("java %s: tags/list: %d %s", mode, res.StatusCode, body)
		}
		if took := time.Since(at); took > upstream.ShortTimeout+2*time.Second {
			t.Errorf("java %s: tags/list took %s", mode, took)
		}
		env.Deps.Upstream.Resume()
		if res, _ := do(t, "GET", env.URL+"/v2/qits/other/tags/list", agent, nil); res.StatusCode == 200 || res.StatusCode == 404 {
			t.Errorf("java %s: tags/list of a name not held here: %d", mode, res.StatusCode)
		}
		// During the pause a push asks Java nothing and waits for nothing.
		at = time.Now()
		if err := crane.Push(image(t, layer(t, 2048)), host+"/qits/app:v"+string(rune('0'+i)), as(ci)); err != nil {
			t.Errorf("java %s: push: %v", mode, err)
		}
		if took := time.Since(at); took > 3*time.Second {
			t.Errorf("java %s: a push during the pause took %s", mode, took)
		}
	}
}
