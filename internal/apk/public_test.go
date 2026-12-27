package apk

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

// publicGet asks the public handler, anonymously.
func publicGet(t *testing.T, base, method, path string) (*http.Response, string) {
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

// latest is the version published last, whatever its version text or code.
func TestPublicLatestPicksTheNewest(t *testing.T) {
	c := &clock{at: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)}
	env := start(t, nil, c.now)
	ci := env.Idp.CIRun(t)
	publish := func(name, version, code, body string, at time.Time) {
		t.Helper()
		c.set(at)
		if res, out := put(t, env, "/"+name+"/"+version, ci, []byte(body), code, certPairs, false); res.StatusCode != 201 {
			t.Fatalf("publish %s: %d %s", version, res.StatusCode, out)
		}
	}
	day := 24 * time.Hour
	base := c.at
	// "9.0" sorts last as text and has the highest code; it was published first.
	app := "qits-landing-kotlinapp"
	publish(app, "9.0", "90", "the oldest", base)
	publish(app, "2026.1218.1", "100", "the newest apk", base.Add(2*day))
	publish(app, "2026.1217.1", "99", "the middle", base.Add(day))
	publish("other", "1.0", "1", "another app", base.Add(3*day))

	public := httptest.NewServer(Public(env.Deps))
	defer public.Close()

	res, out := publicGet(t, public.URL, "GET", PublicPrefix+"/qits-landing-kotlinapp/latest.json")
	want := `{"name":"qits-landing-kotlinapp","version":"2026.1218.1","versionCode":100,"sha256":"` + sha("the newest apk") +
		`","sizeBytes":14,"certificateSha256":"` + certStored +
		`","url":"https://public.qits.` + testkit.Domain + `/artifacts/public/apk/qits-landing-kotlinapp/latest"}`
	if res.StatusCode != 200 || out != want || res.Header.Get("Content-Type") != "application/json; charset=utf-8" || res.Header.Get("Cache-Control") != "no-cache" ||
		res.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Errorf("latest.json: %d %s %v\nwant: %s", res.StatusCode, out, res.Header, want)
	}
	// url names the host the request was made at (qits-5347).
	for _, host := range []string{"public.qits." + testkit.Domain, "qits.public." + testkit.Domain + ":8443", "qits.public." + testkit.Domain} {
		req := httptest.NewRequest("GET", PublicPrefix+"/qits-landing-kotlinapp/latest.json", nil)
		req.Host = host
		rec := httptest.NewRecorder()
		Public(env.Deps).ServeHTTP(rec, req)
		if want := `"url":"https://` + host + PublicPrefix + `/qits-landing-kotlinapp/latest"`; rec.Code != 200 || !strings.Contains(rec.Body.String(), want) {
			t.Errorf("%s: %d %s, want %s", host, rec.Code, rec.Body, want)
		}
	}
	for _, method := range []string{"GET", "HEAD"} {
		res, out := publicGet(t, public.URL, method, PublicPrefix+"/qits-landing-kotlinapp/latest")
		wantBody := "the newest apk"
		if method == "HEAD" {
			wantBody = ""
		}
		if res.StatusCode != 200 || out != wantBody {
			t.Errorf("%s latest: %d %q", method, res.StatusCode, out)
		}
		for name, want := range map[string]string{
			"Content-Type":        ContentType,
			"Content-Disposition": `attachment; filename="qits-landing-kotlinapp-2026.1218.1.apk"`,
			"Content-Length":      "14",
			"Cache-Control":       "no-cache",
			"ETag":                `"` + sha("the newest apk") + `"`,
		} {
			if got := res.Header.Get(name); got != want {
				t.Errorf("%s latest header %s: %q, want %q", method, name, got, want)
			}
		}
	}
	// The public download counts as a read for the GC.
	if e, _, _ := Find(t.Context(), env.Pool, Repository, "qits-landing-kotlinapp", "2026.1218.1"); e.AccessedAt == nil {
		t.Error("a public download did not set accessed_at")
	}
	// Another name has its own latest.
	if _, out := publicGet(t, public.URL, "GET", PublicPrefix+"/other/latest"); out != "another app" {
		t.Errorf("other: %q", out)
	}
}

// A name with no version is 404, and nothing else under the prefix is served.
func TestPublicServesOnlyLatest(t *testing.T) {
	env := start(t, nil, nil)
	if res, out := put(t, env, "/app/1.0", env.Idp.CIRun(t), []byte("bytes"), "1", certHex, false); res.StatusCode != 201 {
		t.Fatalf("publish: %d %s", res.StatusCode, out)
	}
	public := httptest.NewServer(Public(env.Deps))
	defer public.Close()
	for _, c := range []struct{ method, path string }{
		{"GET", PublicPrefix + "/none/latest"},
		{"GET", PublicPrefix + "/none/latest.json"},
		{"HEAD", PublicPrefix + "/none/latest"},
		{"GET", PublicPrefix + "/app/1.0"},
		{"GET", PublicPrefix + "/app"},
		{"GET", PublicPrefix + "/app/"},
		{"GET", PublicPrefix + "/app/latest/"},
		{"GET", PublicPrefix + "/app/latest.jsonx"},
		{"GET", PublicPrefix + "/app/latest/x"},
		{"GET", PublicPrefix + "/App/latest"},
		{"GET", PublicPrefix},
		{"GET", PublicPrefix + "/"},
		{"POST", PublicPrefix + "/app/latest"},
		{"PUT", PublicPrefix + "/app/latest"},
		{"DELETE", PublicPrefix + "/app/latest"},
		{"OPTIONS", PublicPrefix + "/app/latest.json"},
		{"GET", Mount + "/app/1.0"},
		{"GET", "/artifacts/api/repositories/apk/apks"},
		{"GET", "/artifacts/q/health/ready"},
	} {
		res, out := publicGet(t, public.URL, c.method, c.path)
		if res.StatusCode != http.StatusNotFound {
			t.Errorf("%s %s: %d %q, want 404", c.method, c.path, res.StatusCode, out)
		}
		if strings.Contains(out, "bytes") {
			t.Errorf("%s %s: served the apk", c.method, c.path)
		}
	}
	// The one name that has a version answers.
	if res, _ := publicGet(t, public.URL, "GET", PublicPrefix+"/app/latest"); res.StatusCode != 200 {
		t.Errorf("app latest: %d", res.StatusCode)
	}
}
