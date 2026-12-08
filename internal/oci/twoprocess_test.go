package oci

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/crane"
)

// Two instances on one volume and one database, as during every deploy.
// While one of them sweeps (the store lock is held exclusively), a manifest
// PUT on the other one waits. Pulls and blob uploads do not wait.
func TestASweepPausesManifestPUTsOfTheOtherProcess(t *testing.T) {
	env, first := start(t, nil, nil)
	otherURL, _ := second(t, env)
	ci := env.Idp.CIRun(t)
	mustPush(t, image(t, layer(t, 1024)), hostOf(env.URL)+"/qits/base:1", as(ci))

	_, release, err := first.lockStore(t.Context(), false) // the first process sweeps
	if err != nil {
		t.Fatal(err)
	}
	released := false
	defer func() {
		if !released {
			release()
		}
	}()

	// The other process: uploads and pulls go on.
	config, l := randomBlob(t, 200), randomBlob(t, 2048)
	uploadBlob(t, otherURL, "qits/app", ci, config)
	uploadBlob(t, otherURL, "qits/app", ci, l)
	mustPullAll(t, hostOf(otherURL)+"/qits/base:1", as(ci))

	done := make(chan int, 1)
	go func() {
		s, _ := putManifest(t, otherURL, "qits/app", "1", ci, manifestOf(config, l))
		done <- s
	}()
	select {
	case s := <-done:
		t.Fatalf("the manifest PUT did not wait for the sweep: %d", s)
	case <-time.After(500 * time.Millisecond):
	}
	release()
	released = true
	select {
	case s := <-done:
		if s != 201 {
			t.Fatalf("the manifest PUT after the sweep: %d", s)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the manifest PUT never came back")
	}
	mustPullAll(t, hostOf(env.URL)+"/qits/app:1", as(ci))
}

// A writer that cannot get the lock in time is told to retry; nothing hangs.
func TestAManifestPUTGivesUpOnALongSweep(t *testing.T) {
	env, g := start(t, nil, nil)
	ci := env.Idp.CIRun(t)
	config, l := randomBlob(t, 200), randomBlob(t, 2048)
	uploadBlob(t, env.URL, "qits/app", ci, config)
	uploadBlob(t, env.URL, "qits/app", ci, l)
	_, release, err := g.lockStore(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	old := lockWait
	lockWait = 300 * time.Millisecond
	s, body := putManifest(t, env.URL, "qits/app", "1", ci, manifestOf(config, l))
	lockWait = old
	release()
	if s != 503 || !strings.Contains(body, "being swept") {
		t.Fatalf("PUT during a long sweep: %d %s", s, body)
	}
	if s, body := putManifest(t, env.URL, "qits/app", "1", ci, manifestOf(config, l)); s != 201 {
		t.Fatalf("PUT after the sweep: %d %s", s, body)
	}
}

// The hard case: one process collects and sweeps in a loop with no grace
// period at all, while pushes run through both processes. A push may fail
// then (its layers were swept before its manifest came), but no image is
// ever left with a missing blob, and the rows match the store.
func TestSweepAndPushesInTwoProcesses(t *testing.T) {
	for _, c := range []struct {
		name  string
		grace time.Duration
	}{{"no grace period", 0}, {"with a grace period", time.Hour}} {
		t.Run(c.name, func(t *testing.T) {
			env, first := start(t, nil, nil)
			otherURL, _ := second(t, env)
			ci := env.Idp.CIRun(t)
			urls := []string{env.URL, otherURL}
			shared := layer(t, 2048)

			stop := make(chan struct{})
			var sweeps, removed atomic.Int64
			var sweeper sync.WaitGroup
			sweeper.Add(1)
			go func() {
				defer sweeper.Done()
				for {
					select {
					case <-stop:
						return
					default:
					}
					got, err := first.Collect(context.Background(), Collection{Grace: c.grace})
					if err != nil {
						t.Errorf("sweep: %v", err)
						return
					}
					sweeps.Add(1)
					removed.Add(int64(len(got.Blobs)))
					// Leave a gap, so that some pushes fit between two sweeps.
					time.Sleep(time.Duration(sweeps.Load()%4) * 15 * time.Millisecond)
				}
			}()

			const pushers, rounds = 6, 8
			var ok, failed atomic.Int64
			var wg sync.WaitGroup
			for p := range pushers {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for r := range rounds {
						ref := fmt.Sprintf("%s/qits/app-%d:%d", hostOf(urls[(p+r)%2]), p, r)
						err := crane.Push(image(t, shared, layer(t, 1024)), ref, as(ci))
						if err == nil {
							ok.Add(1)
							continue
						}
						failed.Add(1)
						// Only the clean refusals of a push that lost its layers.
						if !strings.Contains(err.Error(), "BLOB_UNKNOWN") && !strings.Contains(err.Error(), "BLOB_UPLOAD_UNKNOWN") && !strings.Contains(err.Error(), "MANIFEST_BLOB_UNKNOWN") {
							t.Errorf("push %s: %v", ref, err)
						}
					}
				}()
			}
			wg.Wait()
			close(stop)
			sweeper.Wait()
			t.Logf("%d pushes ok, %d refused, %d sweeps, %d blobs removed", ok.Load(), failed.Load(), sweeps.Load(), removed.Load())
			if c.grace > 0 && failed.Load() != 0 {
				t.Fatalf("%d pushes failed although the grace period covers them", failed.Load())
			}
			if c.grace > 0 && ok.Load() == 0 {
				t.Fatal("no push went through")
			}
			// Every tag that exists pulls whole, from both processes.
			images, err := first.Images(t.Context(), "qits")
			if err != nil {
				t.Fatal(err)
			}
			var tags int
			for _, img := range images {
				ts, err := first.Tags(t.Context(), "qits", img.Name)
				if err != nil {
					t.Fatal(err)
				}
				for i, tag := range ts {
					tags++
					mustPullAll(t, hostOf(urls[i%2])+"/qits/"+img.Name+":"+tag.Tag, as(ci))
				}
			}
			if int64(tags) != ok.Load() {
				t.Fatalf("%d tags have a row, %d pushes went through", tags, ok.Load())
			}
			if r, err := first.Repair(t.Context()); err != nil || r.Changed() {
				t.Fatalf("the rows and the store differ after the run: %+v %v", r, err)
			}
		})
	}
}

// An upload session is files on the volume plus a signed state in the URL.
// So a chunked upload goes on in another process: the other one of a
// deploy, or the new one after a restart.
func TestAChunkedUploadGoesOnInAnotherProcess(t *testing.T) {
	env, _ := start(t, nil, nil)
	ci := env.Idp.CIRun(t)
	b := randomBlob(t, 300<<10)
	location := startUpload(t, env.URL, "qits/app", ci)
	res, body := do(t, "PATCH", env.URL+location, ci, bytes.NewReader(b.raw[:100<<10]), "Content-Type: application/octet-stream")
	if res.StatusCode != 202 || res.Header.Get("Range") != fmt.Sprintf("0-%d", 100<<10-1) {
		t.Fatalf("first chunk: %d %s %q", res.StatusCode, body, res.Header.Get("Range"))
	}
	location = res.Header.Get("Location")

	// The first process is gone. A new one starts on the same volume.
	otherURL, _ := second(t, env)
	res, _ = do(t, "GET", otherURL+location, ci, nil)
	if res.StatusCode != 204 || res.Header.Get("Range") != fmt.Sprintf("0-%d", 100<<10-1) {
		t.Fatalf("status in the new process: %d %q", res.StatusCode, res.Header.Get("Range"))
	}
	res, body = do(t, "PATCH", otherURL+location, ci, bytes.NewReader(b.raw[100<<10:200<<10]), "Content-Type: application/octet-stream")
	if res.StatusCode != 202 {
		t.Fatalf("second chunk in the new process: %d %s", res.StatusCode, body)
	}
	location = res.Header.Get("Location")

	// The process dies in the middle of the third chunk: some of its bytes
	// are on the volume, but the client never got an answer.
	uuid := strings.Split(strings.TrimPrefix(location, "/v2/qits/app/blobs/uploads/"), "?")[0]
	data := env.Data + "/oci/docker/registry/v2/repositories/qits/app/_uploads/" + uuid + "/data"
	f, err := os.OpenFile(data, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(b.raw[200<<10 : 250<<10]); err != nil {
		t.Fatal(err)
	}
	f.Close()

	// Another new process. The client repeats the chunk at the offset it
	// knows: refused, because the volume holds more.
	thirdURL, _ := second(t, env)
	res, body = do(t, "PATCH", thirdURL+location, ci, bytes.NewReader(b.raw[200<<10:]), "Content-Type: application/octet-stream")
	if res.StatusCode != 416 {
		t.Fatalf("a chunk at a stale offset: %d %s", res.StatusCode, body)
	}
	// It asks where the session stands, and goes on from there.
	res, _ = do(t, "GET", thirdURL+location, ci, nil)
	if res.StatusCode != 204 || res.Header.Get("Range") != fmt.Sprintf("0-%d", 250<<10-1) {
		t.Fatalf("status after the crash: %d %q", res.StatusCode, res.Header.Get("Range"))
	}
	res, body = do(t, "PATCH", thirdURL+res.Header.Get("Location"), ci, bytes.NewReader(b.raw[250<<10:]), "Content-Type: application/octet-stream")
	if res.StatusCode != 202 {
		t.Fatalf("the rest: %d %s", res.StatusCode, body)
	}
	res, body = do(t, "PUT", thirdURL+res.Header.Get("Location")+"&digest="+b.digest, ci, nil)
	if res.StatusCode != 201 {
		t.Fatalf("close: %d %s", res.StatusCode, body)
	}
	res, got := do(t, "GET", env.URL+"/v2/qits/app/blobs/"+b.digest, ci, nil)
	if res.StatusCode != 200 || blobOf([]byte(got)).digest != b.digest {
		t.Fatalf("the blob after three processes: %d, %d bytes", res.StatusCode, len(got))
	}
}
