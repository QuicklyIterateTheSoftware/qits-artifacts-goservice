package maven_test

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

// A read of a file only the Java service has still gets every byte when
// this volume cannot store the copy (here: the temp directory is not
// writable); nothing is stored, the next read asks again (review S6).
func TestACopyThatCannotBeStoredIsStillServed(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only directory")
	}
	java := newJava()
	const p = "eu/wohlben/lib/1.0.0/lib-1.0.0.jar"
	java.files[p] = "the jar bytes"
	s := start(t, java, nil)
	tmp := filepath.Join(s.Data, ".tmp")
	if err := os.Chmod(tmp, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(tmp, 0o750)
	for range 2 {
		req, _ := http.NewRequest("GET", s.URL+mount+p, nil)
		req.Header.Set("Authorization", "Bearer "+s.agent)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("the read failed: %v", err)
		}
		body, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil || res.StatusCode != 200 || string(body) != "the jar bytes" {
			t.Fatalf("status %d, body %q, read error %v", res.StatusCode, body, err)
		}
	}
	if java.count("GET", p) != 2 {
		t.Errorf("the Java service was asked %d times, want 2 (nothing stored)", java.count("GET", p))
	}
}
