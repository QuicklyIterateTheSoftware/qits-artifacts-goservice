package gomod

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/contenthash"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
)

// A Java service that is down, refuses, sends garbage or hangs does not
// break a module held here: @v/list, @latest and the content-hash HEADs
// answer from this store alone, within the short timeout. A publish of a
// new version fails closed, fast, with a clear body; a content-hash read
// of a version not held here is a 502 (review S1).
func TestAJavaOutageKeepsLocalModules(t *testing.T) {
	java := testkit.NewFailingJava(t, nil)
	env := testkit.Start(t, testkit.Options{Families: []app.Family{repositories.Family(), Family(), contenthash.Family()}, Java: java})
	f := &fixture{t, env, env.Idp.CIRun(t), env.Idp.Agent(t)}
	m := prefix + "/lib"
	f.publishVersion(m, "v1.0.0") // no hash
	f.put(at(m, "v1.1.0")+".mod", goMod(m))
	if res, body := f.put(at(m, "v1.1.0")+".zip", moduleZip(m, "v1.1.0"), contenthash.Header, "v1:sha256:"+strings.Repeat("c", 64)); res.StatusCode != 201 {
		t.Fatal(res.StatusCode, body)
	}
	for i, mode := range testkit.Outages {
		java.Set(mode)
		check := func(what string, want int, send func() (*http.Response, string), marked ...bool) {
			t.Helper()
			env.Deps.Upstream.Resume()
			at := time.Now()
			res, body := send()
			if res.StatusCode != want {
				t.Errorf("java %s: %s: %d %q, want %d", mode, what, res.StatusCode, body, want)
			}
			if len(marked) > 0 && (res.Header.Get(upstream.Header) != "unavailable" || res.Header.Get("Cache-Control") != "no-store") {
				t.Errorf("java %s: %s is not marked as this store's alone: %v", mode, what, res.Header)
			}
			if took := time.Since(at); took > upstream.ShortTimeout+2*time.Second {
				t.Errorf("java %s: %s took %s", mode, what, took)
			}
		}
		get := func(p string) func() (*http.Response, string) {
			return func() (*http.Response, string) { return f.get(p) }
		}
		hash := func(v string) func() (*http.Response, string) {
			return func() (*http.Response, string) {
				return f.send("HEAD", env.URL+contenthash.Mount+"/go/"+m+"/-/"+v, f.ci, nil)
			}
		}
		check("@v/list", 200, get("/go/"+Escape(m)+"/@v/list"), true)
		check("@latest", 200, get("/go/"+Escape(m)+"/@latest"), true)
		check("content-hash HEAD of a version with a hash", 200, hash("v1.1.0"))
		check("content-hash HEAD of a version without a hash", 200, hash("v1.0.0"))
		check("content-hash HEAD of newest", 200, hash("newest"))
		check("content-hash HEAD of a version not held here", 502, hash("v9.9.9"))
		v := "v1.2." + string(rune('0'+i))
		check("publish of a new version", 502, func() (*http.Response, string) {
			res, body := f.put(at(m, v)+".mod", goMod(m))
			// html: Java says 200 for the .mod, so the copy fails instead.
			if mode != "html" && !strings.Contains(body, "cannot tell whether") {
				t.Errorf("java %s: the refused publish says %q", mode, body)
			}
			return res, body
		})
	}
	if res, body := f.get("/go/" + Escape(m) + "/@v/list"); res.StatusCode != 200 || body != "v1.0.0\nv1.1.0\n" {
		t.Errorf("the list after the outages: %d %q", res.StatusCode, body)
	}
}
