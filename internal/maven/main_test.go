package maven_test

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/config"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/maven"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const mount = "/artifacts/maven/maven/"

// service is a running service with the Maven family, and its bearers.
type service struct {
	*testkit.Env
	t         *testing.T
	ci, agent string
}

// start runs the service. java, when not nil, is the Java service to copy from.
func start(t *testing.T, java http.Handler, configure func(*config.Config)) *service {
	t.Helper()
	env := testkit.Start(t, testkit.Options{
		Families: []app.Family{repositories.Family(), maven.Family()},
		Java:     java,
		Config:   configure,
	})
	return &service{Env: env, t: t, ci: env.Idp.CIRun(t), agent: env.Idp.Agent(t)}
}

// send makes one request below /artifacts/maven/maven/ (or to an absolute
// path) with a bearer and optional headers ("Name: value").
func (s *service) send(method, path, bearer string, body []byte, headers ...string) (*http.Response, string) {
	s.t.Helper()
	if path == "" || path[0] != '/' {
		path = mount + path
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, s.URL+path, reader)
	if err != nil {
		s.t.Fatal(err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	for _, h := range headers {
		name, value, _ := bytes.Cut([]byte(h), []byte(": "))
		req.Header.Set(string(name), string(value))
	}
	return s.Do(s.t, req)
}

func (s *service) put(path string, body string, headers ...string) (*http.Response, string) {
	s.t.Helper()
	return s.send("PUT", path, s.ci, []byte(body), headers...)
}

func (s *service) get(path string) (*http.Response, string) {
	s.t.Helper()
	return s.send("GET", path, s.agent, nil)
}

// mustPut publishes and fails the test on anything but 201.
func (s *service) mustPut(path, body string) {
	s.t.Helper()
	if res, text := s.put(path, body); res.StatusCode != 201 {
		s.t.Fatalf("PUT %s: %d %s", path, res.StatusCode, text)
	}
}

// expect checks a plain-text answer: status, exact body, content type.
func expect(t *testing.T, what string, res *http.Response, body string, status int, want string) {
	t.Helper()
	if res.StatusCode != status || body != want {
		t.Errorf("%s: got %d %q, want %d %q", what, res.StatusCode, body, status, want)
	}
	if got := res.Header.Get("Content-Type"); got != "text/plain; charset=utf-8" {
		t.Errorf("%s: Content-Type %q", what, got)
	}
}

// storedAt sets when a file's bytes arrived, so <lastUpdated> is known.
func (s *service) storedAt(path string, at time.Time) {
	s.t.Helper()
	tag, err := s.Pool.Exec(context.Background(), "update stored_file set stored_at = $2 where path = $1", "maven/maven/"+path, at)
	if err != nil || tag.RowsAffected() != 1 {
		s.t.Fatalf("stored_at of %s: %v %v", path, tag, err)
	}
}

// onVolume reads a file of the repository "maven" from the volume, or
// reports that it is not there.
func (s *service) onVolume(path string) (string, bool) {
	raw, err := os.ReadFile(filepath.Join(s.Data, "maven", "maven", filepath.FromSlash(path)))
	return string(raw), err == nil
}

// tempIsEmpty fails when an upload left a temp file behind.
func (s *service) tempIsEmpty() {
	s.t.Helper()
	left, _ := os.ReadDir(filepath.Join(s.Data, ".tmp"))
	if len(left) != 0 {
		s.t.Errorf("%d temp files were left behind", len(left))
	}
}

func digest(algorithm, data string) string {
	switch algorithm {
	case "md5":
		sum := md5.Sum([]byte(data))
		return hex.EncodeToString(sum[:])
	case "sha1":
		sum := sha1.Sum([]byte(data))
		return hex.EncodeToString(sum[:])
	case "sha512":
		sum := sha512.Sum512([]byte(data))
		return hex.EncodeToString(sum[:])
	}
	sum := sha256.Sum256([]byte(data))
	return hex.EncodeToString(sum[:])
}

func pom(group, artifact, version string) string {
	return "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<project>\n  <modelVersion>4.0.0</modelVersion>\n  <groupId>" + group +
		"</groupId>\n  <artifactId>" + artifact + "</artifactId>\n  <version>" + version + "</version>\n</project>\n"
}
