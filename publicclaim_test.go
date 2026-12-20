package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/config"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

type fixedToken string

func (f fixedToken) Token(context.Context) (string, error) { return string(f), nil }

// The claim runs only with the switch on and a public address.
func TestThePublicClaimNeedsTheSwitchAndADomain(t *testing.T) {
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
