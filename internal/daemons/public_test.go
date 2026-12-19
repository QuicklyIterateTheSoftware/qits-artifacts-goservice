package daemons

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

func publicDo(t *testing.T, base, method, path string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, base+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	return res, string(raw)
}

// Only the qits CLI is public: its newest version streams, latest.json says
// what it is, and everything else under the prefix is 404.
func TestPublicServesOnlyTheCLI(t *testing.T) {
	env := start(t, nil)
	ci := env.Idp.CIRun(t)
	publish := func(name, version, body string) {
		t.Helper()
		if res, out := send(t, env, "PUT", Mount+"/"+name+"/"+version, ci, []byte(body), false); res.StatusCode != 201 {
			t.Fatalf("publish %s %s: %d %s", name, version, res.StatusCode, out)
		}
		time.Sleep(5 * time.Millisecond) // published_at orders the versions
	}
	publish(PublicArtifact, "2026.1218.1", "the older binary")
	publish(PublicArtifact, "2026.1219.1", "the newest binary")
	publish("qits-ci-daemon", "1.0", "another daemon")

	public := httptest.NewServer(Public(env.Deps))
	defer public.Close()

	for _, method := range []string{"GET", "HEAD"} {
		res, out := publicDo(t, public.URL, method, PublicPrefix+"/qits/latest")
		want := "the newest binary"
		if method == "HEAD" {
			want = ""
		}
		if res.StatusCode != 200 || out != want {
			t.Errorf("%s latest: %d %q", method, res.StatusCode, out)
		}
		for name, w := range map[string]string{
			"Content-Type":        "application/octet-stream",
			"Content-Disposition": `attachment; filename="qits"`,
			"Content-Length":      "17",
			"Cache-Control":       "no-cache",
			"ETag":                `"` + sha("the newest binary") + `"`,
		} {
			if got := res.Header.Get(name); got != w {
				t.Errorf("%s latest header %s: %q, want %q", method, name, got, w)
			}
		}
	}

	wantJSON := `{"name":"qits","artifact":"qits-platform-access-cli","version":"2026.1219.1","sha256":"` + sha("the newest binary") +
		`","sizeBytes":17,"url":"https://public.qits.` + testkit.Domain + `/artifacts/public/cli/qits/latest"}`
	for _, method := range []string{"GET", "HEAD"} {
		res, out := publicDo(t, public.URL, method, PublicPrefix+"/qits/latest.json")
		if method == "HEAD" {
			wantJSON = ""
		}
		if res.StatusCode != 200 || out != wantJSON || res.Header.Get("Cache-Control") != "no-cache" ||
			res.Header.Get("Content-Type") != "application/json; charset=utf-8" {
			t.Errorf("%s latest.json: %d %q %v", method, res.StatusCode, out, res.Header)
		}
	}

	for _, p := range []string{
		"/qits-ci-daemon/latest", "/qits-ci-daemon/latest.json", "/qits-platform-access-cli/latest",
		"/qits/2026.1218.1", "/qits/latest/", "/qits", "/", "/other/latest",
	} {
		if res, out := publicDo(t, public.URL, "GET", PublicPrefix+p); res.StatusCode != 404 {
			t.Errorf("GET %s: %d %q", p, res.StatusCode, out)
		}
	}
	for _, method := range []string{"POST", "PUT", "DELETE"} {
		for _, p := range []string{"/qits/latest", "/qits/latest.json"} {
			if res, _ := publicDo(t, public.URL, method, PublicPrefix+p); res.StatusCode != 404 {
				t.Errorf("%s %s: %d", method, p, res.StatusCode)
			}
		}
	}
	if res, _ := publicDo(t, public.URL, "GET", Mount+"/qits-platform-access-cli/2026.1219.1"); res.StatusCode != 404 {
		t.Errorf("the private wire is served publicly: %d", res.StatusCode)
	}
}

// With no qits binary published, latest is 404 too.
func TestPublicWithoutABinaryIs404(t *testing.T) {
	env := start(t, nil)
	public := httptest.NewServer(Public(env.Deps))
	defer public.Close()
	for _, p := range []string{"/qits/latest", "/qits/latest.json"} {
		if res, _ := publicDo(t, public.URL, "GET", PublicPrefix+p); res.StatusCode != 404 {
			t.Errorf("%s: %d", p, res.StatusCode)
		}
	}
}
