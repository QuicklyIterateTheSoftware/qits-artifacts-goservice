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
	"sync"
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
// the deployer gives, a fake idp, no telemetry, no event bus. The Java
// service is switched off; a test that wants it sets the origin.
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
		"QITS_ARTIFACTS_JAVA_ORIGIN":      config.JavaOff,
		"QITS_ENVIRONMENT":                "",
		"QITS_ARTIFACTS_ACCESS_LOG_FILE":  "",
		"QITS_HTTP_ADDR":                  "127.0.0.1:0",
		"QITS_TLS_CERT_FILE":              "",
		"QITS_TLS_KEY_FILE":               "",
		"QITS_EVENTSTREAM_ENABLED":        "false",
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
	// The ten repositories were seeded at start.
	res, body := get(t, "GET", url+"/artifacts/api/repositories", idp.Agent(t))
	if res.StatusCode != 200 || strings.Count(body, `"name":`) != 10 {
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
		if res, body := get(t, "GET", url+"/artifacts/api/repositories", idp.Agent(t)); res.StatusCode != 200 || strings.Count(body, `"name":`) != 10 {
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
		{"a database that will not migrate", func(t *testing.T) map[string]string {
			return map[string]string{"QITS_RESOURCE_DB_URL": schema(t, "create table repository (x int)")}
		}, "repository"},
		{"an eventstream database that is not there", func(t *testing.T) map[string]string {
			return map[string]string{"QITS_RESOURCE_EVENTSTREAM_URL": strings.Replace(pgtest.DSN(t), "/postgres?", "/no_such_db?", 1)}
		}, "no_such_db"},
		{"a data directory below a file", func(*testing.T) map[string]string {
			return map[string]string{"QITS_ARTIFACTS_DATA_DIR": filepath.Join(file, "data")}
		}, "not a directory"},
		{"a Java origin with a path", func(*testing.T) map[string]string {
			return map[string]string{"QITS_ARTIFACTS_JAVA_ORIGIN": "https://registry-java.qits." + testkit.Domain + "/artifacts"}
		}, "only scheme://host"},
		{"a Java origin that is no URL", func(*testing.T) map[string]string {
			return map[string]string{"QITS_ARTIFACTS_JAVA_ORIGIN": "registry.example"}
		}, "QITS_ARTIFACTS_JAVA_ORIGIN"},
		{"no Java origin and no environment name", func(*testing.T) map[string]string {
			return map[string]string{"QITS_ARTIFACTS_JAVA_ORIGIN": "", "QITS_ENVIRONMENT": ""}
		}, "QITS_ENVIRONMENT"},
		// The own bearer must not go there: refused at start, not at the first read.
		{"a Java origin on plain http outside the overlay", func(*testing.T) map[string]string {
			return map[string]string{"QITS_ARTIFACTS_JAVA_ORIGIN": "http://registry.example.com"}
		}, "this service's bearer goes only to"},
		{"a Java origin on a private address", func(*testing.T) map[string]string {
			return map[string]string{"QITS_ARTIFACTS_JAVA_ORIGIN": "http://10.0.0.1:80"}
		}, "this service's bearer goes only to"},
		{"a Java origin on https that is no platform host", func(*testing.T) map[string]string {
			return map[string]string{"QITS_ARTIFACTS_JAVA_ORIGIN": "https://evil.com"}
		}, "this service's bearer goes only to"},
		{"a Java origin that only looks like a platform host", func(*testing.T) map[string]string {
			return map[string]string{"QITS_ARTIFACTS_JAVA_ORIGIN": "https://qits." + testkit.Domain + ".evil.com", "QITS_ENVIRONMENT": "dev"}
		}, "this service's bearer goes only to"},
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

// javaSeen is a fake Java service that notes each request and its credential.
type javaSeen struct {
	url   string
	mu    sync.Mutex
	asked []string
	auth  []string
}

func fakeJava(t *testing.T) *javaSeen {
	t.Helper()
	j := &javaSeen{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		j.mu.Lock()
		j.asked = append(j.asked, r.Method+" "+r.URL.Path)
		j.auth = append(j.auth, strings.Join(r.Header.Values("Authorization"), ","))
		j.mu.Unlock()
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	j.url = srv.URL
	return j
}

func (j *javaSeen) requests() (asked, auth []string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return append([]string(nil), j.asked...), append([]string(nil), j.auth...)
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

// The service as main starts it, with a Java service: a read miss asks the
// Java service with the token the idp gave the service's own client. The
// caller's credential does not go there.
func TestRunSendsItsOwnBearerUpstream(t *testing.T) {
	idp, _ := environment(t)
	java := fakeJava(t)
	idpURL, grants := ownGrant(t, idp)
	t.Setenv("QITS_RESOURCE_IDP_URL", idpURL)
	t.Setenv("QITS_ARTIFACTS_JAVA_ORIGIN", java.url)
	url, stop := serve(t)

	agent := idp.Agent(t)
	const path = "/artifacts/maven/maven/a/b/1/b-1.jar"
	// The Java service does not have it either: the family's own 404.
	if res, body := get(t, "GET", url+path, agent); res.StatusCode != 404 {
		t.Errorf("a miss here and there: %d %s", res.StatusCode, body)
	}
	asked, auth := java.requests()
	if len(asked) == 0 {
		t.Fatal("the Java service was not asked")
	}
	for i, got := range auth {
		if got != "Bearer "+idp.Own(t) {
			t.Errorf("%s: Authorization = %q, want the service's own bearer", asked[i], got)
		}
		if strings.Contains(got, agent) {
			t.Errorf("%s: the caller's bearer went upstream", asked[i])
		}
	}
	if grants.Load() == 0 {
		t.Error("the service did not ask the idp for its own token")
	}
	// A request the gate refuses is not asked upstream.
	before := len(asked)
	if res, _ := get(t, "GET", url+path, ""); res.StatusCode != 401 {
		t.Errorf("a read without a credential: %d", res.StatusCode)
	}
	if asked, _ := java.requests(); len(asked) != before {
		t.Errorf("the Java service was asked for a caller the gate refused: %v", asked[before:])
	}
	if err := stop(); err != nil {
		t.Fatalf("run ended with %v", err)
	}
}

// When the idp gives the service no token of its own, nothing goes to the
// Java service: not the caller's bearer, and no request without one. The
// answer is a failure, not a 404: the service cannot tell that the artifact
// is absent.
func TestRunSendsNothingUpstreamWithoutItsOwnBearer(t *testing.T) {
	idp, _ := environment(t) // the fake idp refuses the grant of the own client
	java := fakeJava(t)
	t.Setenv("QITS_ARTIFACTS_JAVA_ORIGIN", java.url)
	url, stop := serve(t)

	res, body := get(t, "GET", url+"/artifacts/maven/maven/a/b/1/b-1.jar", idp.Agent(t))
	if res.StatusCode < 500 {
		t.Errorf("a miss with no bearer to ask the Java service with: %d %s; want a 5xx", res.StatusCode, body)
	}
	if asked, _ := java.requests(); len(asked) != 0 {
		t.Errorf("the Java service was asked without the service's own bearer: %v", asked)
	}
	if err := stop(); err != nil {
		t.Fatalf("run ended with %v", err)
	}
}

// With no origin set, the Java service is the wire alias of the environment:
// the copy is on. Here no such host exists, so a miss is a failure and not
// the 404 of a service that stands alone.
func TestRunJavaOriginDefaultsFromTheEnvironment(t *testing.T) {
	idp, _ := environment(t)
	idpURL, _ := ownGrant(t, idp)
	t.Setenv("QITS_RESOURCE_IDP_URL", idpURL)
	t.Setenv("QITS_ARTIFACTS_JAVA_ORIGIN", "")
	t.Setenv("QITS_ENVIRONMENT", "no-such-environment-for-this-test")
	url, stop := serve(t)
	res, body := get(t, "GET", url+"/artifacts/maven/maven/a/b/1/b-1.jar", idp.Agent(t))
	if res.StatusCode != 502 {
		t.Errorf("a miss with the default Java origin out of reach: %d %s; want 502", res.StatusCode, body)
	}
	if err := stop(); err != nil {
		t.Fatalf("run ended with %v", err)
	}

	// Switched off, the same read is a plain 404.
	t.Setenv("QITS_ARTIFACTS_JAVA_ORIGIN", "OFF")
	url, stop = serve(t)
	if res, body := get(t, "GET", url+"/artifacts/maven/maven/a/b/1/b-1.jar", idp.Agent(t)); res.StatusCode != 404 {
		t.Errorf("a miss with the Java service off: %d %s; want 404", res.StatusCode, body)
	}
	if err := stop(); err != nil {
		t.Fatalf("run ended with %v", err)
	}
}
