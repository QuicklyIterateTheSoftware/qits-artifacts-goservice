package oci

import (
	"net/http"
	"sync"
	"testing"

	"github.com/google/go-containerregistry/pkg/crane"
)

// A copy on a read that is slower than a push never sets the tag back to
// what the Java service holds: a tag written here wins (review S2).
func TestACopyOnReadKeepsATagPushedMeanwhile(t *testing.T) {
	j := newJava()
	var once sync.Once
	arrived, release := make(chan struct{}), make(chan struct{})
	slowFirst := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" && r.URL.Path == "/v2/qits/app/manifests/latest" {
			first := false
			once.Do(func() { first = true })
			if first {
				close(arrived)
				<-release
			}
		}
		j.ServeHTTP(w, r)
	})
	env, _ := start(t, slowFirst, nil)
	host, javaHost := hostOf(env.URL), hostOf(env.Deps.Config.JavaOrigin)
	agent, ci := env.Idp.Agent(t), env.Idp.CIRun(t)

	old := image(t, layer(t, 1024))
	mustPush(t, old, javaHost+"/qits/app:latest")
	oldDigest := digestOf(t, old).String()

	done := make(chan int)
	go func() {
		res, _ := do(t, "GET", env.URL+"/v2/qits/app/manifests/latest", agent, nil)
		done <- res.StatusCode
	}()
	<-arrived // the read missed here and now waits for the Java service

	// A CI run pushes a new image under the tag, by raw HTTP (no manifest read).
	cfg, l := blobOf([]byte(`{"architecture":"amd64","os":"linux","rootfs":{"type":"layers","diff_ids":[]}}`)), randomBlob(t, 2048)
	uploadBlob(t, env.URL, "qits/app", ci, cfg)
	uploadBlob(t, env.URL, "qits/app", ci, l)
	m := manifestOf(cfg, l)
	if code, body := putManifest(t, env.URL, "qits/app", "latest", ci, m); code != 201 {
		t.Fatalf("push: %d %s", code, body)
	}
	close(release)
	<-done

	got, err := crane.Digest(host+"/qits/app:latest", as(agent))
	if err != nil {
		t.Fatal(err)
	}
	row, _ := tagRow(t, env, "app", "latest")
	if got != m.digest || row.Digest != m.digest || row.Source != SourcePublish {
		t.Fatalf("the tag pushed as %s is served as %s (the Java service's old image is %s); row: %s source %s", m.digest, got, oldDigest, row.Digest, row.Source)
	}
}
