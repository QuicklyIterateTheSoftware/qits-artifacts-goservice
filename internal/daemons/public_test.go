package daemons

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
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
	// As the guard of publicclaim sets it.
	req.Host = "public.qits." + testkit.Domain
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	return res, string(raw)
}

// Of the qits CLI the newest version is public and nothing else: it streams,
// latest.json says what it is, and everything else under the prefix is 404.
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

	// url names the host the request was made at (qits-5347).
	for _, host := range []string{"public.qits." + testkit.Domain, "qits.public." + testkit.Domain + ":8443", "qits.public." + testkit.Domain} {
		req := httptest.NewRequest("GET", PublicPrefix+"/qits/latest.json", nil)
		req.Host = host
		rec := httptest.NewRecorder()
		Public(env.Deps).ServeHTTP(rec, req)
		if want := `"url":"https://` + host + PublicPrefix + `/qits/latest"`; rec.Code != 200 || !strings.Contains(rec.Body.String(), want) {
			t.Errorf("%s: %d %s, want %s", host, rec.Code, rec.Body, want)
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

// The list is all that is public. Who adds a name here makes a file readable
// for everybody without a sign-in.
func TestThePublicNames(t *testing.T) {
	want := []publicFile{
		{"qits", "qits-platform-access-cli", "qits", false},
		{"nodes-join", "nodes-join", "nodes-join.sh", true},
		{"nodes-agent-linux-amd64", "nodes-agent-linux-amd64", "nodes-agent", true},
		{"nodes-agent-linux-arm64", "nodes-agent-linux-arm64", "nodes-agent", true},
	}
	if !slices.Equal(publicFiles, want) {
		t.Errorf("public are %+v", publicFiles)
	}
}

// The files of the nodes' agent have explicit versions too, which stay what
// they are when a newer release comes.
func TestPublicServesTheNodesFiles(t *testing.T) {
	env := start(t, nil)
	ci := env.Idp.CIRun(t)
	publish := func(name, version, body string) {
		t.Helper()
		if res, out := send(t, env, "PUT", Mount+"/"+name+"/"+version, ci, []byte(body), false); res.StatusCode != 201 {
			t.Fatalf("publish %s %s: %d %s", name, version, res.StatusCode, out)
		}
		time.Sleep(5 * time.Millisecond) // published_at orders the versions
	}
	public := httptest.NewServer(Public(env.Deps))
	defer public.Close()
	const older, newer = "2026.1224.150941", "2026.1224.154704"
	const forever = "public, max-age=31536000, immutable"
	files := map[string]string{"nodes-join": "nodes-join.sh", "nodes-agent-linux-amd64": "nodes-agent", "nodes-agent-linux-arm64": "nodes-agent"}

	check := func(name, version, is, cache string) {
		t.Helper()
		body := name + " of " + is
		path := PublicPrefix + "/" + name + "/" + version
		for _, method := range []string{"GET", "HEAD"} {
			wantBody := body
			wantJSON := fmt.Sprintf(`{"name":%q,"artifact":%q,"version":%q,"sha256":%q,"sizeBytes":%d,"url":%q}`, name, name, is, sha(body), len(body),
				"https://public.qits."+testkit.Domain+PublicPrefix+"/"+name+"/"+is)
			if method == "HEAD" {
				wantBody, wantJSON = "", ""
			}
			res, out := publicDo(t, public.URL, method, path)
			if res.StatusCode != 200 || out != wantBody || res.Header.Get("Cache-Control") != cache || res.Header.Get("ETag") != `"`+sha(body)+`"` ||
				res.Header.Get("Content-Disposition") != `attachment; filename="`+files[name]+`"` {
				t.Errorf("%s %s: %d %q %v", method, path, res.StatusCode, out, res.Header)
			}
			if res, out := publicDo(t, public.URL, method, path+".json"); res.StatusCode != 200 || out != wantJSON || res.Header.Get("Cache-Control") != cache {
				t.Errorf("%s %s.json: %d %q %v", method, path, res.StatusCode, out, res.Header)
			}
		}
	}
	for name := range files {
		publish(name, older, name+" of "+older)
		check(name, "latest", older, "no-cache")
		publish(name, newer, name+" of "+newer)
		check(name, "latest", newer, "no-cache")
		check(name, newer, newer, forever)
		check(name, older, older, forever)
	}

	publish("qits-ci-daemon", older, "another daemon")
	publish(PublicArtifact, older, "the CLI")
	for _, p := range []string{
		"/qits-ci-daemon/" + older, "/qits-ci-daemon/" + older + ".json", "/qits-ci-daemon/latest", // on no list
		"/qits/" + older, "/qits/" + older + ".json", "/qits-platform-access-cli/" + older, // the CLI has no versions
		"/nodes-join/2026.1.1", "/nodes-join/2026.1.1.json", "/nodes-join", "/nodes-join/", "/nodes-join/" + older + "/", "/nodes-join/.json",
		"/nodes-agent/latest", "/nodes-agent-linux-riscv64/latest", "/nodes-join/../qits-ci-daemon/" + older,
		"/nodes-join/..%2Fqits-ci-daemon%2F" + older, "/nodes%2Djoin/latest", "/nodes-join%2Flatest",
	} {
		if res, out := publicDo(t, public.URL, "GET", PublicPrefix+p); res.StatusCode != 404 {
			t.Errorf("GET %s: %d %q", p, res.StatusCode, out)
		}
	}
	for _, method := range []string{"POST", "PUT", "DELETE"} {
		for _, p := range []string{"/nodes-join/latest", "/nodes-join/" + older, "/nodes-join/9.json"} {
			if res, _ := publicDo(t, public.URL, method, PublicPrefix+p); res.StatusCode != 404 {
				t.Errorf("%s %s: %d", method, p, res.StatusCode)
			}
		}
	}
}
