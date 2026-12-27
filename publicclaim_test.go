package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/apk"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/daemons"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/oci"
	"qits.wohlben.eu/qits-integrations-golib/publicclaim"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

type fixedToken string

func (f fixedToken) Token(context.Context) (string, error) { return string(f), nil }

// noIngress keeps the host's own variables out of a test.
func noIngress(t *testing.T) {
	t.Setenv(publicclaim.EnvEndpointHost, "")
	t.Setenv(publicclaim.EnvEndpointPort, "")
}

// Without the deployer's variables nothing is registered.
func TestThePublicClaimNeedsTheDeployersVariables(t *testing.T) {
	noIngress(t)
	if startPublicClaim(context.Background(), fixedToken("t"), &app.Deps{Log: quiet}, quiet) != nil {
		t.Fatal("it claims with no public host")
	}
}

// With the ingress variables and no QITS_DOMAIN the service still registers at
// the public ingress: it dials the named address, and ends with its context.
func TestThePublicIngressNeedsNoDomain(t *testing.T) {
	t.Setenv("QITS_DOMAIN", "")
	t.Setenv("QITS_WORKLOAD_CERTIFICATE_URL", "https://127.0.0.1:1/certificates/api/workload-certificates")
	entry, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer entry.Close()
	_, port, _ := net.SplitHostPort(entry.Addr().String())
	t.Setenv(publicclaim.EnvEndpointHost, "127.0.0.1")
	t.Setenv(publicclaim.EnvEndpointPort, port)
	d := &app.Deps{Log: quiet}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := startPublicClaim(ctx, fixedToken("t"), d, quiet)
	if done == nil {
		t.Fatal("no registration")
	}
	dialled := make(chan error, 1)
	go func() {
		conn, err := entry.Accept()
		if err == nil {
			conn.Close()
		}
		dialled <- err
	}()
	select {
	case err := <-dialled:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the ingress was not dialled")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the registration did not end with its context")
	}
}

// The ingress is given the prefixes, the handler and a workload certificate,
// and the channel closes only when it has drained. One that fails closes it.
func TestTheRegistrationStartsAndDrains(t *testing.T) {
	t.Setenv(publicclaim.EnvEndpointHost, "qits.public.example.test")
	t.Setenv(publicclaim.EnvEndpointPort, "443")
	t.Setenv("QITS_WORKLOAD_CERTIFICATE_URL", "https://127.0.0.1:1/certificates/api/workload-certificates")
	old := servePublicIngress
	defer func() { servePublicIngress = old }()
	started, drained := make(chan publicclaim.Options, 1), make(chan struct{})
	servePublicIngress = func(ctx context.Context, o publicclaim.Options) error {
		started <- o
		<-ctx.Done()
		<-drained
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := startPublicClaim(ctx, fixedToken("t"), &app.Deps{Log: quiet}, quiet)
	select {
	case got := <-started:
		if !slices.Equal(got.Prefixes, publicPrefixes) || got.Handler == nil || got.Workload == nil {
			t.Errorf("%+v", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("it did not start")
	}
	cancel()
	select {
	case <-done:
		t.Fatal("done before it drained")
	case <-time.After(100 * time.Millisecond):
	}
	close(drained)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("not done after it drained")
	}

	servePublicIngress = func(context.Context, publicclaim.Options) error { return errors.New("refused") }
	select {
	case <-startPublicClaim(context.Background(), fixedToken("t"), &app.Deps{Log: quiet}, quiet):
	case <-time.After(10 * time.Second):
		t.Fatal("not done after a failure")
	}
}

// endpoints.yml and the code name the same paths, with the access meant.
func TestTheDeclarationMatchesTheCode(t *testing.T) {
	var declared struct {
		Version   int `yaml:"version"`
		Endpoints []struct {
			HTTPS  string `yaml:"https"`
			Access string `yaml:"access"`
		} `yaml:"endpoints"`
	}
	raw, err := os.ReadFile(".config/qits/endpoints.yml")
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(raw, &declared); err != nil {
		t.Fatal(err)
	}
	endpoints := map[string]string{}
	for _, e := range declared.Endpoints {
		endpoints[e.HTTPS] = e.Access
	}
	want := map[string]string{apk.PublicPrefix: "open", daemons.PublicPrefix: "open", daemons.QitsPrefix: "key", oci.PublicPrefix: "key"}
	if declared.Version != 1 || !maps.Equal(endpoints, want) {
		t.Errorf("endpoints.yml %v, want %v", endpoints, want)
	}
	if got, want := slices.Sorted(maps.Keys(endpoints)), slices.Sorted(slices.Values(publicPrefixes)); !slices.Equal(got, want) {
		t.Errorf("declared %v, the code registers %v", got, want)
	}
}

func TestAwaitingTheClaimIsBounded(t *testing.T) {
	awaitPublicClaim(nil, time.Hour, quiet) // no claim: no wait
	start := time.Now()
	awaitPublicClaim(make(chan struct{}), 50*time.Millisecond, quiet)
	if waited := time.Since(start); waited > 5*time.Second {
		t.Fatalf("waited %s", waited)
	}
}

// With the claim on, the store serves as before, the public route is not on
// its own mux, and it stops.
func TestRunServesWithThePublicClaimOn(t *testing.T) {
	environment(t)
	// Nothing listens there: the claim keeps trying.
	t.Setenv(publicclaim.EnvEndpointHost, "127.0.0.1")
	t.Setenv(publicclaim.EnvEndpointPort, "1")
	t.Setenv("QITS_WORKLOAD_CERTIFICATE_URL", "https://127.0.0.1:1/certificates/api/workload-certificates")
	url, stop := serve(t)
	if res, body := get(t, "GET", url+"/artifacts/q/health/ready", ""); res.StatusCode != http.StatusOK {
		t.Fatalf("ready: %d %s", res.StatusCode, body)
	}
	if res, _ := get(t, "GET", url+"/artifacts/public/apk/x/latest.json", ""); res.StatusCode == http.StatusOK {
		t.Fatal("the public route is served on the service's own address")
	}
	start := time.Now()
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 15*time.Second {
		t.Fatalf("the stop took %s", took)
	}
}

// The claim's handler routes the three public prefixes and nothing else.
func TestThePublicHandlerRoutesOnlyItsPrefixes(t *testing.T) {
	h := publicHandler(&app.Deps{Log: quiet})
	for _, p := range []string{"/artifacts/public/cli", "/artifacts/public/x/latest", "/artifacts/daemons/qits-platform-access-cli/1", "/artifacts/q/health/ready"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", p, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s: %d", p, rec.Code)
		}
	}
	// A path under the CLI or the companion prefix reaches its handler, which
	// 404s other paths before any database read.
	for _, p := range []string{"/artifacts/public/cli/other/latest", "/artifacts/public/companion", "/artifacts/public/companion/other/latest"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", p, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s: %d", p, rec.Code)
		}
	}
}
