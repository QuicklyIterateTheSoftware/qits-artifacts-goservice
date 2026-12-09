package npm

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A tarball whose file is gone while its row stays: the content-hash read
// answers 404 (so a CI run publishes again), and the republish of the same
// bytes puts the file back. The republish still answers 403, as the Java
// service does for any republish (review S3).
func TestARepublishRestoresALostTarball(t *testing.T) {
	c := newClient(t, start(t, nil, nil))
	first := doc("@qits/lost", "1.0.0")
	c.mustPublish(first, "X-Artifacts-Content-Hash", "v1:sha256:"+strings.Repeat("a", 64))
	pkg, _ := parsePackage("@qits/lost")
	rel, err := tarballPath("npm", pkg, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(c.env.Data, filepath.FromSlash(rel))); err != nil {
		t.Fatal(err)
	}
	if res, body := c.do("GET", "/artifacts/content-hashes/npm/@qits%2flost/-/1.0.0", c.any, ""); res.StatusCode != 404 {
		t.Errorf("the content-hash read of a version whose tarball is gone: %d %s", res.StatusCode, body)
	}
	if res, body := c.publish(first); res.StatusCode != 403 {
		t.Errorf("the republish: %d %s", res.StatusCode, body)
	}
	if _, body := c.get("/npm/@qits/lost/-/lost-1.0.0.tgz"); body != string(first.tarball) {
		t.Error("the republish did not put the tarball back")
	}
	if res, body := c.do("GET", "/artifacts/content-hashes/npm/@qits%2flost/-/1.0.0", c.any, ""); res.StatusCode != 200 {
		t.Errorf("the content-hash read after the republish: %d %s", res.StatusCode, body)
	}
}
