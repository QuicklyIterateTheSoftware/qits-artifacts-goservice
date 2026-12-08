package maven_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/ingress"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/maven"
)

// secondProcess is the Maven family of a second service process on the
// same volume and database, as during a deploy. It has its own view of the
// volume and its own publish guard; the guard checks the bearer itself.
func secondProcess(t *testing.T, s *service) http.Handler {
	t.Helper()
	volume, err := blobfs.Open(s.Data)
	if err != nil {
		t.Fatal(err)
	}
	d := *s.Deps
	d.Volume = volume
	d.Files = &files.Files{Volume: volume, DB: s.Pool}
	d.Guard = &ingress.PublishGuard{Validator: s.Deps.Auth, Log: s.Deps.Log}
	mux := http.NewServeMux()
	maven.Register(mux, &d)
	return d.Guard.Middleware(mux)
}

// race sends one PUT per body to path, every second one through the second
// process, all at once. It returns the statuses.
func race(t *testing.T, s *service, path string, bodies []string) []int {
	t.Helper()
	other := secondProcess(t, s)
	statuses := make([]int, len(bodies))
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i, body := range bodies {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if i%2 == 0 {
				res, _ := s.put(path, body)
				statuses[i] = res.StatusCode
				return
			}
			req := httptest.NewRequest("PUT", mount+path, strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+s.ci)
			w := httptest.NewRecorder()
			other.ServeHTTP(w, req)
			statuses[i] = w.Code
		}()
	}
	close(start)
	wg.Wait()
	return statuses
}

// Two processes deploy different bytes to one release path at once:
// exactly one wins, the others are told 403, and the file is the winner's.
func TestTwoWritersOnOneReleasePath(t *testing.T) {
	s := start(t, nil, nil)
	path := "eu/wohlben/qits/raced/1.0.0/raced-1.0.0.jar"
	bodies := make([]string, 16)
	for i := range bodies {
		bodies[i] = strings.Repeat(string(rune('a'+i)), 4000)
	}
	winner := -1
	for i, status := range race(t, s, path, bodies) {
		switch status {
		case 201:
			if winner >= 0 {
				t.Fatalf("two winners: %d and %d", winner, i)
			}
			winner = i
		case 403:
		default:
			t.Fatalf("writer %d: %d", i, status)
		}
	}
	if winner < 0 {
		t.Fatal("no writer won")
	}
	if _, body := s.get(path); body != bodies[winner] {
		t.Errorf("the served file is not the winner's: %.10q", body)
	}
	row, _ := s.Deps.Files.Get(context.Background(), "maven/maven/"+path)
	if got, _ := s.onVolume(path); digest("sha256", got) != row.Sha256 || got != bodies[winner] {
		t.Error("the file on the volume is not the row's")
	}
	if _, sum := s.get(path + ".sha1"); sum != digest("sha1", bodies[winner]) {
		t.Errorf("the checksum is not the winner's: %s", sum)
	}
	if all, _ := maven.ListFiles(context.Background(), s.Pool, "maven"); len(all) != 1 {
		t.Errorf("rows: %d", len(all))
	}
	s.tempIsEmpty()
}

// The same bytes from two processes at once: every deploy is a success.
func TestTwoWritersWithTheSameBytes(t *testing.T) {
	s := start(t, nil, nil)
	path := "eu/wohlben/qits/raced/1.0.0/raced-1.0.0.pom"
	bodies := make([]string, 12)
	for i := range bodies {
		bodies[i] = "the same pom"
	}
	for i, status := range race(t, s, path, bodies) {
		if status != 201 {
			t.Errorf("writer %d: %d", i, status)
		}
	}
	if _, body := s.get(path); body != "the same pom" {
		t.Errorf("served: %q", body)
	}
	s.tempIsEmpty()
}

// Two processes overwrite one literal -SNAPSHOT file at once: every deploy
// is a success, and the file on the volume is the one the row names.
func TestTwoWritersOnOneSnapshotFile(t *testing.T) {
	s := start(t, nil, nil)
	path := "eu/wohlben/qits/raced/1.0-SNAPSHOT/raced-1.0-SNAPSHOT.jar"
	for round := range 5 {
		bodies := make([]string, 12)
		for i := range bodies {
			bodies[i] = strings.Repeat(string(rune('a'+i)), 3000+round)
		}
		for i, status := range race(t, s, path, bodies) {
			if status != 201 {
				t.Fatalf("writer %d: %d", i, status)
			}
		}
		row, err := s.Deps.Files.Get(context.Background(), "maven/maven/"+path)
		got, _ := s.onVolume(path)
		if err != nil || digest("sha256", got) != row.Sha256 || int64(len(got)) != row.SizeBytes || digest("sha1", got) != *row.Sha1 {
			t.Fatalf("round %d: the file on the volume is not the row's (%v)", round, err)
		}
		if _, body := s.get(path); body != got {
			t.Fatalf("round %d: served other bytes than stored", round)
		}
	}
	s.tempIsEmpty()
}

// A delete and a deploy of the same release at once, from two processes:
// afterwards the file is either gone with its row, or there with its row.
func TestADeleteRacesADeploy(t *testing.T) {
	s := start(t, nil, nil)
	ctx := context.Background()
	path := "eu/wohlben/qits/raced/2.0.0/raced-2.0.0.jar"
	other := secondProcess(t, s)
	for round := range 20 {
		s.mustPut(path, "first")
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			if _, err := maven.DeleteVersion(ctx, s.Deps, "maven", "eu.wohlben.qits", "raced", "2.0.0"); err != nil {
				t.Errorf("delete: %v", err)
			}
		}()
		go func() {
			defer wg.Done()
			req := httptest.NewRequest("PUT", mount+path, strings.NewReader("second"))
			req.Header.Set("Authorization", "Bearer "+s.ci)
			w := httptest.NewRecorder()
			other.ServeHTTP(w, req)
			if w.Code != 201 && w.Code != 403 { // 403: it met "first" before the delete
				t.Errorf("deploy: %d %s", w.Code, w.Body)
			}
		}()
		wg.Wait()
		row, err := s.Deps.Files.Get(ctx, "maven/maven/"+path)
		got, onDisk := s.onVolume(path)
		switch {
		case err == nil && (!onDisk || digest("sha256", got) != row.Sha256):
			t.Fatalf("round %d: a row without its file (on the volume: %v %q)", round, onDisk, got)
		case err != nil && onDisk:
			// A file without a row is not served; the next deploy replaces it.
			if res, _ := s.get(path); res.StatusCode != 404 {
				t.Fatalf("round %d: a file without a row is served: %d", round, res.StatusCode)
			}
		}
		if err == nil {
			if _, err := maven.DeleteVersion(ctx, s.Deps, "maven", "eu.wohlben.qits", "raced", "2.0.0"); err != nil {
				t.Fatal(err)
			}
		}
		_ = os.Remove(filepath.Join(s.Data, "maven", "maven", filepath.FromSlash(path)))
	}
}
