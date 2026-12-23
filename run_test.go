package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	neturl "net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/config"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
	"qits.wohlben.eu/qits-integrations-golib/pgtest"
)

// schema makes a fresh schema on the package's Postgres and returns a
// database URL that uses it. Each statement in setup runs in it first.
func schema(t *testing.T, setup ...string) string {
	t.Helper()
	dsn := pgtest.DSN(t)
	ctx := context.Background()
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	name := "t_" + hex.EncodeToString(b)
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "drop schema "+name+" cascade")
		admin.Close()
	})
	if _, err := admin.Exec(ctx, "create schema "+name); err != nil {
		t.Fatal(err)
	}
	for _, s := range setup {
		if _, err := admin.Exec(ctx, "set search_path = "+name+"; "+s); err != nil {
			t.Fatal(err)
		}
	}
	return dsn + "&currentSchema=" + name
}

// environment sets everything run reads for a working service: the settings
// the deployer gives, a fake idp, no telemetry, no event bus.
func environment(t *testing.T) (idp *testkit.Idp, data string) {
	t.Helper()
	mainDB, esDB := schema(t), schema(t)
	idp = testkit.NewIdp(t)
	data = t.TempDir()
	for k, v := range map[string]string{
		"QITS_DOMAIN":                     testkit.Domain,
		"QITS_TELEMETRY_ENDPOINT":         "",
		"QITS_RESOURCE_IDP_URL":           idp.URL,
		"QITS_RESOURCE_IDP_CLIENT_ID":     testkit.OwnClientID,
		"QITS_RESOURCE_IDP_CLIENT_SECRET": testkit.OwnClientSecret,
		"QITS_RESOURCE_DB_URL":            mainDB,
		"QITS_RESOURCE_EVENTSTREAM_URL":   esDB,
		"QITS_ARTIFACTS_DATA_DIR":         data,
		"QITS_ENVIRONMENT":                "",
		"QITS_ARTIFACTS_ACCESS_LOG_FILE":  "",
		"QITS_HTTP_ADDR":                  "127.0.0.1:0",
		"QITS_TLS_CERT_FILE":              "",
		"QITS_TLS_KEY_FILE":               "",
		"QITS_EVENTSTREAM_ENABLED":        "false",
		// No claim on qits-public: a test that wants it turns it on.
		"QITS_PUBLIC_CLAIM_ENABLED": "false",
		// qits-certificates: nothing listens here, and it is no platform
		// host, so the holder sends nothing. A test that wants it sets a fake.
		"QITS_CERTIFICATES_CLIENT_URL": "https://127.0.0.1:1/certificates/api/public-certificate",
	} {
		t.Setenv(k, v)
	}
	return idp, data
}

// serve runs the service as main does and returns its address.
func serve(t *testing.T) (string, func() error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	addr := make(chan net.Addr, 1)
	done := make(chan error, 1)
	go func() { done <- run(ctx, func(a, _ net.Addr) { addr <- a }) }()
	stop := func() error {
		cancel()
		select {
		case err := <-done:
			return err
		case <-time.After(time.Minute):
			t.Fatal("run did not stop")
			return nil
		}
	}
	select {
	case a := <-addr:
		return "http://" + a.String(), stop
	case err := <-done:
		cancel()
		t.Fatalf("run stopped at start: %v", err)
	case <-time.After(time.Minute):
		cancel()
		t.Fatal("run did not start")
	}
	return "", nil
}

func get(t *testing.T, method, url, bearer string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	return res, string(raw)
}

// The whole service as main starts it, from the environment alone.
func TestRunServesAndStops(t *testing.T) {
	idp, data := environment(t)
	// A temp file a crashed process left behind long ago, and a young one
	// that may be the other process's.
	if err := os.MkdirAll(filepath.Join(data, ".tmp"), 0o700); err != nil {
		t.Fatal(err)
	}
	old, young := filepath.Join(data, ".tmp", "old"), filepath.Join(data, ".tmp", "young")
	for _, f := range []string{old, young} {
		if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	long := time.Now().Add(-2 * config.DefaultTempMaxAge)
	if err := os.Chtimes(old, long, long); err != nil {
		t.Fatal(err)
	}
	accessLog := filepath.Join(t.TempDir(), "access.log")
	t.Setenv("QITS_ARTIFACTS_ACCESS_LOG_FILE", accessLog)

	url, stop := serve(t)

	if res, body := get(t, "GET", url+"/artifacts/q/health/ready", ""); res.StatusCode != 200 ||
		!strings.Contains(body, `"database"`) || !strings.Contains(body, `"eventstream database"`) || !strings.Contains(body, `"volume"`) {
		t.Errorf("ready: %d %s", res.StatusCode, body)
	}
	if res, _ := get(t, "GET", url+"/artifacts/q/health/live", ""); res.StatusCode != 200 {
		t.Errorf("live: %d", res.StatusCode)
	}
	if res, _ := get(t, "GET", url+"/artifacts/api/repositories", ""); res.StatusCode != 401 {
		t.Errorf("a read without a credential: %d", res.StatusCode)
	}
	res, _ := get(t, "GET", url+"/v2/", "")
	if res.StatusCode != 401 || !strings.Contains(res.Header.Get("Www-Authenticate"), `/token",service="`) {
		t.Errorf("/v2/: %d %q", res.StatusCode, res.Header.Values("Www-Authenticate"))
	}
	// The eleven repositories were seeded at start.
	res, body := get(t, "GET", url+"/artifacts/api/repositories", idp.Agent(t))
	if res.StatusCode != 200 || strings.Count(body, `"name":`) != 11 {
		t.Errorf("repositories: %d %s", res.StatusCode, body)
	}
	if res, _ := get(t, "GET", url+"/artifacts/maven/maven/a/b/1/b-1.jar", idp.Agent(t)); res.StatusCode != 404 { // the Maven family's 404: nothing is stored
		t.Errorf("a family route: %d", res.StatusCode)
	}
	if res, _ := get(t, "PUT", url+"/artifacts/maven/maven/a/b/1/b-1.jar", idp.Agent(t)); res.StatusCode != 403 {
		t.Errorf("a publish by an agent: %d", res.StatusCode)
	}
	if res, _ := get(t, "PUT", url+"/artifacts/api/repositories/x", idp.Agent(t)); res.StatusCode != 403 {
		t.Errorf("a repository made by an agent: %d", res.StatusCode)
	}
	if res, body := get(t, "GET", url+"/artifacts/q/openapi", idp.Agent(t)); res.StatusCode != 200 || !strings.Contains(body, "openapi: 3.1.0") {
		t.Errorf("the API document: %d", res.StatusCode)
	}

	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("the old temp file was not removed at start: %v", err)
	}
	if _, err := os.Stat(young); err != nil {
		t.Errorf("a young temp file was removed: %v", err)
	}
	if err := stop(); err != nil {
		t.Fatalf("run ended with %v", err)
	}
	raw, _ := os.ReadFile(accessLog)
	if !strings.Contains(string(raw), "GET /v2/ 401\n") || !strings.Contains(string(raw), "PUT /artifacts/maven/maven/a/b/1/b-1.jar 403\n") {
		t.Errorf("the access log: %q", raw)
	}
}

// A second process on the same database and volume starts beside the first:
// what a start-first deploy does.
func TestTwoProcessesStartOnOneDatabaseAndVolume(t *testing.T) {
	idp, _ := environment(t)
	first, stopFirst := serve(t)
	second, stopSecond := serve(t)
	for _, url := range []string{first, second} {
		if res, body := get(t, "GET", url+"/artifacts/api/repositories", idp.Agent(t)); res.StatusCode != 200 || strings.Count(body, `"name":`) != 11 {
			t.Errorf("%s: %d %s", url, res.StatusCode, body)
		}
	}
	if err := stopFirst(); err != nil {
		t.Error(err)
	}
	if res, _ := get(t, "GET", second+"/artifacts/q/health/ready", ""); res.StatusCode != 200 {
		t.Errorf("the second process after the first stopped: %d", res.StatusCode)
	}
	if err := stopSecond(); err != nil {
		t.Error(err)
	}
}

// There is no mode that starts without its settings.
func TestRunRefusesToStart(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		set  func(t *testing.T) map[string]string
		want string
	}{
		{"no database", func(*testing.T) map[string]string { return map[string]string{"QITS_RESOURCE_DB_URL": ""} }, "QITS_RESOURCE_DB_URL"},
		{"no eventstream database", func(*testing.T) map[string]string { return map[string]string{"QITS_RESOURCE_EVENTSTREAM_URL": ""} }, "QITS_RESOURCE_EVENTSTREAM_URL"},
		{"no idp client", func(*testing.T) map[string]string { return map[string]string{"QITS_RESOURCE_IDP_CLIENT_ID": ""} }, "QITS_RESOURCE_IDP_CLIENT_ID"},
		{"no idp client secret", func(*testing.T) map[string]string { return map[string]string{"QITS_RESOURCE_IDP_CLIENT_SECRET": ""} }, "QITS_RESOURCE_IDP_CLIENT_SECRET"},
		{"no domain", func(*testing.T) map[string]string { return map[string]string{"QITS_DOMAIN": ""} }, "QITS_DOMAIN"},
		{"a module prefix of a public host", func(*testing.T) map[string]string { return map[string]string{"QITS_GO_MODULE_PREFIX": "github.com"} }, "QITS_GO_MODULE_PREFIX"},
		{"a database that will not migrate", func(t *testing.T) map[string]string {
			return map[string]string{"QITS_RESOURCE_DB_URL": schema(t, "create table repository (x int)")}
		}, "repository"},
		{"an eventstream database that is not there", func(t *testing.T) map[string]string {
			return map[string]string{"QITS_RESOURCE_EVENTSTREAM_URL": otherDatabase(t, pgtest.DSN(t), "no_such_db")}
		}, "no_such_db"},
		{"a data directory below a file", func(*testing.T) map[string]string {
			return map[string]string{"QITS_ARTIFACTS_DATA_DIR": filepath.Join(file, "data")}
		}, "not a directory"},
		{"half a certificate", func(*testing.T) map[string]string { return map[string]string{"QITS_TLS_CERT_FILE": file} }, "QITS_TLS"},
		{"a certificate that does not load", func(*testing.T) map[string]string {
			return map[string]string{"QITS_TLS_CERT_FILE": file, "QITS_TLS_KEY_FILE": file}
		}, "refusing to start"},
		{"an address that cannot be listened on", func(*testing.T) map[string]string {
			return map[string]string{"QITS_HTTP_ADDR": "127.0.0.1:not-a-port"}
		}, "not-a-port"},
	} {
		t.Run(c.name, func(t *testing.T) {
			environment(t)
			for k, v := range c.set(t) {
				t.Setenv(k, v)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			err := run(ctx, func(net.Addr, net.Addr) { cancel() })
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("run answered %v, want an error that names %q", err, c.want)
			}
		})
	}
}

// ownGrant stands in front of the fake idp and also answers the grant of the
// service's own client, with a qits:system token. Everything else is the
// fake idp's answer.
func ownGrant(t *testing.T, idp *testkit.Idp) (url string, grants *atomic.Int32) {
	t.Helper()
	target, err := neturl.Parse(idp.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(&neturl.URL{Scheme: target.Scheme, Host: target.Host})
	grants = &atomic.Int32{}
	own := idp.Own(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, secret, _ := r.BasicAuth()
		if r.Method == http.MethodPost && r.URL.Path == "/idp/token" && id == testkit.OwnClientID && secret == testkit.OwnClientSecret {
			grants.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": own, "token_type": "Bearer", "expires_in": 3600})
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/idp", grants
}

// otherDatabase is dsn naming the database name instead. It swaps the URL's
// path rather than a "/postgres" substring, so it holds whatever database
// pgtest hands out.
func otherDatabase(t *testing.T, dsn, name string) string {
	t.Helper()
	u, err := neturl.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	return u.String()
}

// A download from PyPI that is under way when the service stops: run ends
// the fetch and leaves no temp file.
func TestRunEndsTheFetchesFromUpstream(t *testing.T) {
	idp, data := environment(t)
	const file = "ab/cd/0123456789abcdef0123456789abcdef0123456789abcdef0123456789ab/tiny-1.zip"
	gone := make(chan struct{})
	var up *httptest.Server
	up = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/packages/"+file {
			_, _ = io.WriteString(w, `{"files":[{"filename":"tiny-1.zip","url":"`+up.URL+"/packages/"+file+`","hashes":{"sha256":"`+strings.Repeat("0", 64)+`"}}]}`)
			return
		}
		_, _ = w.Write(make([]byte, 1<<20))
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
		close(gone)
	}))
	defer up.Close()
	t.Setenv("QITS_ARTIFACTS_PYPI_PROXY_UPSTREAM", up.URL+"/simple/")
	t.Setenv("QITS_ARTIFACTS_PYPI_PROXY_FILES_UPSTREAM", up.URL+"/packages/")
	url, stop := serve(t)
	if res, _ := get(t, "GET", url+"/artifacts/pypi/pypi/simple/tiny/", idp.Agent(t)); res.StatusCode != 200 {
		t.Fatalf("the project page: %d", res.StatusCode)
	}
	req, _ := http.NewRequest("GET", url+"/artifacts/pypi/pypi/files/"+file, nil)
	req.Header.Set("Authorization", "Bearer "+idp.Agent(t))
	res, err := http.DefaultClient.Do(req)
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("the file: %v %v", res, err)
	}
	res.Body.Close() // the client leaves, the fetch goes on
	select {
	case <-gone:
		t.Fatal("the fetch ended with its client")
	case <-time.After(200 * time.Millisecond):
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	left, err := os.ReadDir(filepath.Join(data, ".tmp"))
	if err != nil || len(left) != 0 {
		t.Errorf("temp files after the stop: %v %v", left, err)
	}
	select {
	case <-gone:
	case <-time.After(5 * time.Second):
		t.Error("the fetch goes on after the stop")
	}
}
