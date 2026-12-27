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

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/config"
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

// The claim runs only with the switch on and a public address or an ingress.
func TestThePublicClaimNeedsTheSwitchAndADomain(t *testing.T) {
	noIngress(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d := &app.Deps{Log: quiet}
	t.Setenv("QITS_DOMAIN", "example.test")
	if startPublicClaim(ctx, config.Config{PublicClaim: false}, fixedToken("t"), d, quiet) != nil {
		t.Fatal("it claims with the switch off")
	}
	t.Setenv("QITS_DOMAIN", "")
	if startPublicClaim(ctx, config.Config{PublicClaim: true}, fixedToken("t"), d, quiet) != nil {
		t.Fatal("it claims with no public address")
	}
}

// A claim that gets nowhere (no workload certificate, no qits-public) ends
// with ctx, at once.
func TestThePublicClaimEndsWithItsContext(t *testing.T) {
	noIngress(t)
	t.Setenv("QITS_DOMAIN", "example.test")
	// Nowhere the bearer may go: the workload certificate is refused
	// before any token is minted.
	t.Setenv("QITS_WORKLOAD_CERTIFICATE_URL", "https://127.0.0.1:1/certificates/api/workload-certificates")
	ctx, cancel := context.WithCancel(context.Background())
	done := startPublicClaim(ctx, config.Config{PublicClaim: true}, fixedToken("t"), &app.Deps{Log: quiet}, quiet)
	if done == nil {
		t.Fatal("no claim with the switch on and a domain")
	}
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the claim did not end with its context")
	}
}

// With the ingress variables and no QITS_DOMAIN the service still registers at
// the public ingress: it dials the named address, and the switch turns it off.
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
	if startPublicClaim(ctx, config.Config{PublicClaim: false}, fixedToken("t"), d, quiet) != nil {
		t.Fatal("it registers with the switch off")
	}
	done := startPublicClaim(ctx, config.Config{PublicClaim: true}, fixedToken("t"), d, quiet)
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

// Both entries are started with the same prefixes, handler and workload
// certificate, one that fails does not stop the other, and the channel closes
// only when both have drained.
func TestBothEntriesStartAndBothDrain(t *testing.T) {
	noIngress(t)
	t.Setenv("QITS_DOMAIN", "example.test")
	t.Setenv("QITS_WORKLOAD_CERTIFICATE_URL", "https://127.0.0.1:1/certificates/api/workload-certificates")
	oldQitsPublic, oldIngress := serveQitsPublic, servePublicIngress
	defer func() { serveQitsPublic, servePublicIngress = oldQitsPublic, oldIngress }()
	type entry struct {
		started chan publicclaim.Options
		drained chan struct{}
	}
	fake := func(e entry) func(context.Context, publicclaim.Options) error {
		return func(ctx context.Context, o publicclaim.Options) error {
			e.started <- o
			<-ctx.Done()
			<-e.drained
			return nil
		}
	}
	for _, last := range []int{0, 1} {
		var entries [2]entry
		for i := range entries {
			entries[i] = entry{make(chan publicclaim.Options, 1), make(chan struct{})}
		}
		serveQitsPublic, servePublicIngress = fake(entries[0]), fake(entries[1])
		ctx, cancel := context.WithCancel(context.Background())
		done := startPublicClaim(ctx, config.Config{PublicClaim: true}, fixedToken("t"), &app.Deps{Log: quiet}, quiet)
		var got [2]publicclaim.Options
		for i, e := range entries {
			select {
			case got[i] = <-e.started:
			case <-time.After(10 * time.Second):
				t.Fatalf("entry %d did not start", i)
			}
			if !slices.Equal(got[i].Prefixes, publicPrefixes) || got[i].Handler == nil {
				t.Errorf("entry %d: %+v", i, got[i])
			}
		}
		if got[0].Workload != got[1].Workload {
			t.Error("the entries do not share the workload certificate")
		}
		cancel()
		close(entries[1-last].drained)
		select {
		case <-done:
			t.Fatalf("done before entry %d drained", last)
		case <-time.After(100 * time.Millisecond):
		}
		close(entries[last].drained)
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("not done after both drained")
		}
	}

	// One that fails leaves the other running.
	serveQitsPublic = func(context.Context, publicclaim.Options) error { return errors.New("refused") }
	other := entry{make(chan publicclaim.Options, 1), make(chan struct{})}
	close(other.drained)
	servePublicIngress = fake(other)
	ctx, cancel := context.WithCancel(context.Background())
	done := startPublicClaim(ctx, config.Config{PublicClaim: true}, fixedToken("t"), &app.Deps{Log: quiet}, quiet)
	<-other.started
	select {
	case <-done:
		t.Fatal("the failure of one entry ended the other")
	case <-time.After(100 * time.Millisecond):
	}
	cancel()
	<-done
}

// endpoints.yml, public.yml and the code name the same paths, the two files
// with the same access.
func TestTheDeclarationsMatchTheCode(t *testing.T) {
	type path struct {
		Prefix string `yaml:"prefix"`
		HTTPS  string `yaml:"https"`
		Access string `yaml:"access"`
	}
	var declared struct {
		Public, Endpoints struct {
			Version   int    `yaml:"version"`
			Claims    []path `yaml:"claims"`
			Endpoints []path `yaml:"endpoints"`
		}
	}
	read := func(file string, into any) {
		t.Helper()
		raw, err := os.ReadFile(".config/qits/" + file)
		if err != nil {
			t.Fatal(err)
		}
		if err := yaml.Unmarshal(raw, into); err != nil {
			t.Fatal(err)
		}
	}
	read("public.yml", &declared.Public)
	read("endpoints.yml", &declared.Endpoints)
	public, endpoints := map[string]string{}, map[string]string{}
	for _, c := range declared.Public.Claims {
		public[c.Prefix] = c.Access
	}
	for _, e := range declared.Endpoints.Endpoints {
		endpoints[e.HTTPS] = e.Access
	}
	if declared.Endpoints.Version != 1 || !maps.Equal(public, endpoints) {
		t.Errorf("public.yml %v, endpoints.yml %v", public, endpoints)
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
	noIngress(t)
	t.Setenv("QITS_PUBLIC_CLAIM_ENABLED", "true")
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
