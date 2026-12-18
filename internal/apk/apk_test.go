package apk

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/config"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// The certificate digest in its two spellings, and as stored.
var (
	certHex    = strings.Repeat("AB", 32)
	certPairs  = strings.TrimSuffix(strings.Repeat("AB:", 32), ":")
	certStored = strings.Repeat("ab", 32)
)

// clock is a settable test clock.
type clock struct {
	mu sync.Mutex
	at time.Time
}

func (c *clock) now() time.Time  { c.mu.Lock(); defer c.mu.Unlock(); return c.at }
func (c *clock) set(t time.Time) { c.mu.Lock(); defer c.mu.Unlock(); c.at = t }

func start(t *testing.T, cfg func(*config.Config), now func() time.Time) *testkit.Env {
	t.Helper()
	return testkit.Start(t, testkit.Options{Families: []app.Family{repositories.Family(), Family()}, Config: cfg, Now: now})
}

// put publishes with the two headers; a header given as "-" is left out.
func put(t *testing.T, env *testkit.Env, path, bearer string, body []byte, code, cert string, chunked bool) (*http.Response, string) {
	t.Helper()
	var r io.Reader = bytes.NewReader(body)
	if chunked {
		r = io.MultiReader(r) // hides the length
	}
	req, err := http.NewRequest("PUT", env.URL+Mount+path, r)
	if err != nil {
		t.Fatal(err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if code != "-" {
		req.Header.Set(HeaderVersionCode, code)
	}
	if cert != "-" {
		req.Header.Set(HeaderCertificate, cert)
	}
	return env.Do(t, req)
}

func get(t *testing.T, env *testkit.Env, method, path, bearer string) (*http.Response, string) {
	t.Helper()
	return env.Request(t, method, Mount+path, bearer, "")
}

func sha(b string) string {
	sum := sha256.Sum256([]byte(b))
	return hex.EncodeToString(sum[:])
}

var instant = regexp.MustCompile(`"\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?Z"`)

func TestPublishAndRead(t *testing.T) {
	env := start(t, func(c *config.Config) { c.Limits.APK = 64; c.Limits.Body = 1000 }, nil)
	ci, agent := env.Idp.CIRun(t), env.Idp.Agent(t)
	ctx := t.Context()
	pkg := "PK\x03\x04 an apk <of> & co"
	digest := sha(pkg)

	// Who may publish: only a CI run. The refusal is plain text.
	for name, bearer := range map[string]string{"an agent": agent, "an admin": env.Idp.Admin(t), "a service": env.Idp.System(t)} {
		res, out := put(t, env, "/qits-landing-kotlinapp/1.0", bearer, []byte(pkg), "7", certHex, false)
		if res.StatusCode != 403 || !strings.HasPrefix(out, "only a CI run publishes; ") || res.Header.Get("Content-Type") != "text/plain; charset=utf-8" {
			t.Errorf("%s publishes: %d %q", name, res.StatusCode, out)
		}
	}
	if res, _ := put(t, env, "/qits-landing-kotlinapp/1.0", "", []byte(pkg), "7", certHex, false); res.StatusCode != 401 {
		t.Errorf("a publish without a token: %d", res.StatusCode)
	}
	if all, _ := List(ctx, env.Pool, Repository); len(all) != 0 {
		t.Fatalf("a refused publish stored something: %v", all)
	}

	// The publish and its receipt. The colon spelling is stored as hex.
	res, out := put(t, env, "/qits-landing-kotlinapp/1.0", ci, []byte(pkg), "7", certPairs, false)
	if res.StatusCode != 201 || res.Header.Get("Content-Type") != "application/json; charset=utf-8" {
		t.Fatalf("publish: %d %s %v", res.StatusCode, out, res.Header)
	}
	want := `{"name":"qits-landing-kotlinapp","version":"1.0","versionCode":7,"digest":"sha256:` + digest +
		`","sizeBytes":21,"certificateSha256":"` + certStored + `","publishedAt":"T"}`
	if got := instant.ReplaceAllString(out, `"T"`); got != want {
		t.Errorf("receipt: %s\nwant:    %s", got, want)
	}
	onDisk, err := os.ReadFile(filepath.Join(env.Data, "apk", "apk", "qits-landing-kotlinapp", "qits-landing-kotlinapp-1.0.apk"))
	if err != nil || string(onDisk) != pkg {
		t.Errorf("the file on the volume: %q %v", onDisk, err)
	}
	row, err := env.Deps.Files.Get(ctx, "apk/apk/qits-landing-kotlinapp/qits-landing-kotlinapp-1.0.apk")
	if err != nil || row.Sha256 != digest || *row.PublishedBy != "ci-run-1" || row.Source != files.SourcePublish {
		t.Errorf("the stored_file row: %+v %v", row, err)
	}

	// A version never changes: 409 for the same bytes and for other bytes.
	conflict := "version 1.0 of qits-landing-kotlinapp is already published (sha256:" + digest + "); apk versions are immutable — publish a new version"
	for _, again := range []string{pkg, "other bytes"} {
		res, out := put(t, env, "/qits-landing-kotlinapp/1.0", ci, []byte(again), "8", certHex, false)
		if res.StatusCode != 409 || out != conflict {
			t.Errorf("re-publish of %q: %d %q", again, res.StatusCode, out)
		}
	}

	// GET and HEAD, for the read roles.
	for _, method := range []string{"GET", "HEAD"} {
		res, out := get(t, env, method, "/qits-landing-kotlinapp/1.0", agent)
		wantBody := pkg
		if method == "HEAD" {
			wantBody = ""
		}
		if res.StatusCode != 200 || out != wantBody {
			t.Errorf("%s: %d %q", method, res.StatusCode, out)
		}
		for name, want := range map[string]string{
			"Content-Type": ContentType, "Content-Length": "21", "ETag": `"` + digest + `"`,
			"Content-Disposition": `attachment; filename="qits-landing-kotlinapp-1.0.apk"`,
			HeaderVersionCode:     "7", HeaderCertificate: certStored, "Cache-Control": "public, max-age=31536000, immutable",
		} {
			if got := res.Header.Get(name); got != want {
				t.Errorf("%s header %s: %q, want %q", method, name, got, want)
			}
		}
	}
	if res, _ := get(t, env, "GET", "/qits-landing-kotlinapp/1.0", ""); res.StatusCode != 401 {
		t.Errorf("a read without a token: %d", res.StatusCode)
	}
	if res, _ := get(t, env, "GET", "/qits-landing-kotlinapp/1.0", env.Idp.Mint(t, []string{"qits:user"}, nil)); res.StatusCode != 403 {
		t.Errorf("a read without a read role: %d", res.StatusCode)
	}
	// A read moves accessed_at.
	if e, _, _ := Find(ctx, env.Pool, Repository, "qits-landing-kotlinapp", "1.0"); e.AccessedAt == nil {
		t.Error("a read did not set accessed_at")
	}

	// Every refusal, with its exact sentence.
	for _, c := range []struct {
		name, method, path string
		body               []byte
		code, cert         string
		chunked            bool
		status             int
		want               string
	}{
		{"no version code", "PUT", "/a/2.0", []byte(pkg), "-", certHex, false, 400, "the header X-Artifacts-Apk-Version-Code is required: the package's versionCode"},
		{"a zero version code", "PUT", "/a/2.0", []byte(pkg), "0", certHex, false, 400, "X-Artifacts-Apk-Version-Code must be a positive integer, not '0'"},
		{"a negative version code", "PUT", "/a/2.0", []byte(pkg), "-3", certHex, false, 400, "X-Artifacts-Apk-Version-Code must be a positive integer, not '-3'"},
		{"a version code that is no number", "PUT", "/a/2.0", []byte(pkg), "7a", certHex, false, 400, "X-Artifacts-Apk-Version-Code must be a positive integer, not '7a'"},
		{"a version code over a bigint", "PUT", "/a/2.0", []byte(pkg), "9999999999999999999", certHex, false, 400, "X-Artifacts-Apk-Version-Code must be a positive integer, not '9999999999999999999'"},
		{"no certificate", "PUT", "/a/2.0", []byte(pkg), "7", "-", false, 400, "the header X-Artifacts-Apk-Certificate-Sha256 is required: the SHA-256 of the signing certificate"},
		{"a short certificate", "PUT", "/a/2.0", []byte(pkg), "7", certHex[:62], false, 400, "X-Artifacts-Apk-Certificate-Sha256 must be a SHA-256: 64 hex characters, or 32 upper-case pairs separated by colons"},
		{"a certificate that is no hex", "PUT", "/a/2.0", []byte(pkg), "7", strings.Repeat("zz", 32), false, 400, "X-Artifacts-Apk-Certificate-Sha256 must be a SHA-256: 64 hex characters, or 32 upper-case pairs separated by colons"},
		{"lower-case pairs", "PUT", "/a/2.0", []byte(pkg), "7", strings.ToLower(certPairs), false, 400, "X-Artifacts-Apk-Certificate-Sha256 must be a SHA-256: 64 hex characters, or 32 upper-case pairs separated by colons"},
		{"the version latest", "PUT", "/a/latest", []byte(pkg), "7", certHex, false, 400, "'latest' is not a version: it names the public route"},
		{"an empty body", "PUT", "/a/2.0", []byte{}, "7", certHex, false, 400, "an empty body is not an apk"},
		{"exactly the cap", "PUT", "/a/cap", bytes.Repeat([]byte("x"), 64), "7", certHex, false, 201, ""},
		{"over the cap", "PUT", "/a/2.0", bytes.Repeat([]byte("x"), 65), "7", certHex, false, 413, "Upload exceeds the repository type's size cap of 64 bytes"},
		{"over the cap, chunked", "PUT", "/a/2.0", bytes.Repeat([]byte("x"), 65), "7", certHex, true, 413, "Upload exceeds the repository type's size cap of 64 bytes"},
		{"over the global ceiling", "PUT", "/a/2.0", bytes.Repeat([]byte("x"), 1001), "7", certHex, false, 413, ""},
		{"no such version", "GET", "/a/9.9", nil, "", "", false, 404, "no such apk: a version 9.9"},
		{"DELETE", "DELETE", "/a/cap", nil, "", "", false, 405, "this apk repository does not implement delete"},
		{"no list route", "GET", "/a", nil, "", "", false, 404, "not a route this apk repository serves: /artifacts/apk/a"},
		{"the bare mount", "GET", "", nil, "", "", false, 404, "not a route this apk repository serves: /artifacts/apk"},
		{"an upper-case name", "GET", "/A/1.0", nil, "", "", false, 404, "not a route this apk repository serves: /artifacts/apk/A/1.0"},
		{"POST", "POST", "/a/1.0", []byte("x"), "", "", false, 404, "not a route this apk repository serves: /artifacts/apk/a/1.0"},
	} {
		var res *http.Response
		var out string
		if c.method == "PUT" {
			res, out = put(t, env, c.path, ci, c.body, c.code, c.cert, c.chunked)
		} else {
			res, out = get(t, env, c.method, c.path, agent)
		}
		if res.StatusCode != c.status || (c.status != 201 && out != c.want) {
			t.Errorf("%s: %d %q, want %d %q", c.name, res.StatusCode, out, c.status, c.want)
		}
	}
	if _, ok, _ := Find(ctx, env.Pool, Repository, "a", "2.0"); ok {
		t.Error("a refused publish left a row")
	}
	if left, _ := os.ReadDir(filepath.Join(env.Data, ".tmp")); len(left) != 0 {
		t.Errorf("temp files left: %v", left)
	}

	// The Go API for the GC and the explorer.
	all, err := List(ctx, env.Pool, Repository)
	if err != nil || len(all) != 2 || all[0].Name != "a" || all[1].Name != "qits-landing-kotlinapp" || all[0].StoredAt.IsZero() ||
		all[1].VersionCode != 7 || all[1].CertificateSHA256 != certStored {
		t.Errorf("List: %+v %v", all, err)
	}
	if items, size, err := env.Deps.CounterOf("APK_PACKAGES")(ctx, Repository); err != nil || items != 2 || size != 21+64 {
		t.Errorf("counter: %d items, %d bytes, %v", items, size, err)
	}
	if ok, err := Delete(ctx, env.Deps, Repository, "a", "cap"); !ok || err != nil {
		t.Fatalf("Delete: %v %v", ok, err)
	}
	if _, err := os.Stat(filepath.Join(env.Data, "apk", "apk", "a", "a-cap.apk")); !os.IsNotExist(err) {
		t.Errorf("the file after Delete: %v", err)
	}
	// No tombstone: a collected version may be published again.
	if res, out := put(t, env, "/a/cap", ci, []byte("new bytes"), "9", certHex, false); res.StatusCode != 201 {
		t.Errorf("re-publish after Delete: %d %s", res.StatusCode, out)
	}
}

func TestHeaderParsing(t *testing.T) {
	for in, want := range map[string]int64{"1": 1, "2147483647": 2147483647, "9223372036854775807": 9223372036854775807} {
		if got, ok := ParseVersionCode(in); !ok || got != want {
			t.Errorf("ParseVersionCode(%q) = %d, %v", in, got, ok)
		}
	}
	for _, in := range []string{"", "0", "01", "+1", "-1", "1.0", " 1", "9223372036854775808"} {
		if _, ok := ParseVersionCode(in); ok {
			t.Errorf("ParseVersionCode(%q) accepted", in)
		}
	}
	for in, want := range map[string]string{certHex: certStored, certStored: certStored, certPairs: certStored} {
		if got, ok := ParseCertificate(in); !ok || got != want {
			t.Errorf("ParseCertificate(%q) = %q, %v", in, got, ok)
		}
	}
	for _, in := range []string{"", certHex + "a", certHex[:63], strings.ToLower(certPairs), certPairs + ":AB", strings.ReplaceAll(certPairs, ":", "-")} {
		if _, ok := ParseCertificate(in); ok {
			t.Errorf("ParseCertificate(%q) accepted", in)
		}
	}
}

// Without the repository row every route answers 404.
func TestRepositoryRowMissing(t *testing.T) {
	env := testkit.Start(t, testkit.Options{Families: []app.Family{Family()}})
	want := `no such apk repository 'apk'; create it with PUT /artifacts/api/repositories/apk {"type":"apk-packages"}`
	if res, out := get(t, env, "GET", "/a/1.0", env.Idp.Agent(t)); res.StatusCode != 404 || out != want {
		t.Errorf("GET: %d %q", res.StatusCode, out)
	}
	if res, out := put(t, env, "/a/1.0", env.Idp.CIRun(t), []byte("x"), "1", certHex, false); res.StatusCode != 404 || out != want {
		t.Errorf("PUT: %d %q", res.StatusCode, out)
	}
	public := httptest.NewServer(Public(env.Deps))
	defer public.Close()
	if res, err := http.Get(public.URL + PublicPrefix + "/a/latest.json"); err != nil || res.StatusCode != 404 {
		t.Errorf("public: %v %v", res, err)
	}
}

// Many publishers of one version at once: one wins, the others get the 409.
func TestTwoWritersOverHTTP(t *testing.T) {
	env := start(t, nil, nil)
	ci := env.Idp.CIRun(t)
	const n = 8
	statuses := make(chan int, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, _ := put(t, env, "/race/1.0", ci, []byte("bytes of writer "+string(rune('a'+i))), "1", certHex, false)
			statuses <- res.StatusCode
		}()
	}
	wg.Wait()
	close(statuses)
	count := map[int]int{}
	for s := range statuses {
		count[s]++
	}
	if count[201] != 1 || count[409] != n-1 {
		t.Fatalf("statuses: %v", count)
	}
	e, ok, err := Find(t.Context(), env.Pool, Repository, "race", "1.0")
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	if raw, _ := os.ReadFile(filepath.Join(env.Data, e.Path)); sha(string(raw)) != e.SHA256 {
		t.Error("the file is not the winner's bytes")
	}
}
