package docs_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"net/http"
	"sort"
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/config"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/docs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// start runs the docs family with the seeded repositories. java, when set,
// is the Java service the upstream points at.
func start(t testing.TB, java http.Handler, cfg func(*config.Config)) *testkit.Env {
	t.Helper()
	return testkit.Start(t, testkit.Options{
		Families: []app.Family{repositories.Family(), docs.Family()},
		Java:     java,
		Config:   cfg,
	})
}

// entry is one entry of a test archive. A zero typeflag is a regular file.
type entry struct {
	name     string
	body     string
	typeflag byte
	link     string
}

// tarball builds a .tar.gz with the entries in the given order.
func tarball(t testing.TB, entries ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for _, e := range entries {
		flag := e.typeflag
		if flag == 0 {
			flag = tar.TypeReg
		}
		hdr := &tar.Header{Name: e.name, Typeflag: flag, Mode: 0o644, Linkname: e.link}
		if flag == tar.TypeReg {
			hdr.Size = int64(len(e.body))
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if flag == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// site builds a bundle from a map of path to content, in path order.
func site(t testing.TB, files map[string]string) []byte {
	t.Helper()
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	entries := make([]entry, 0, len(names))
	for _, name := range names {
		entries = append(entries, entry{name: name, body: files[name]})
	}
	return tarball(t, entries...)
}

// send makes one request with a bearer and extra headers.
func send(t testing.TB, env *testkit.Env, method, path, bearer string, body []byte, headers map[string]string) (*http.Response, string) {
	t.Helper()
	var r *bytes.Reader
	req, err := http.NewRequest(method, env.URL+path, nil)
	if body != nil {
		r = bytes.NewReader(body)
		req, err = http.NewRequest(method, env.URL+path, r)
	}
	if err != nil {
		t.Fatal(err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	for k, v := range headers {
		req.Header[k] = []string{v} // as written: Go would rewrite the name's case
	}
	return env.Do(t, req)
}

// publish PUTs a bundle as a CI run and fails the test unless it is 201.
func publish(t testing.TB, env *testkit.Env, name, version string, bundle []byte, meta map[string]string) string {
	t.Helper()
	headers := map[string]string{"Content-Type": "application/gzip"}
	for k, v := range meta {
		headers["X-Artifacts-Meta-"+k] = v
	}
	res, body := send(t, env, "PUT", docs.Mount+"/docs/"+name+"/-/"+version, env.Idp.CIRun(t), bundle, headers)
	if res.StatusCode != 201 {
		t.Fatalf("publish %s@%s: %d %s", name, version, res.StatusCode, body)
	}
	return body
}
