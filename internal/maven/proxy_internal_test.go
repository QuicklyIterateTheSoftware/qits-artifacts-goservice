package maven

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/config"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/proxyhttp"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func TestMavenFetchUpstreamFallsBackOn403(t *testing.T) {
	var seen []string
	h := &handler{
		d: &app.Deps{
			Config: config.Config{Mirror: config.DefaultMirror()},
			Log:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		},
		upstream: &proxyhttp.Client{
			HTTP: &http.Client{
				Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					seen = append(seen, r.URL.Host)
					if r.URL.Host == "repo1.maven.org" {
						return &http.Response{
							StatusCode: http.StatusForbidden,
							Body:       io.NopCloser(strings.NewReader("blocked")),
							Header:     make(http.Header),
						}, nil
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader("fallback-ok")),
						Header:     make(http.Header),
					}, nil
				}),
			},
		},
	}

	res, err := h.fetchUpstream(context.Background(), "central", "org/example/a/1.0/a-1.0.pom", nil)
	if err != nil {
		t.Fatalf("fetchUpstream failed: %v", err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusOK || string(body) != "fallback-ok" {
		t.Fatalf("got %d %q, want 200 fallback-ok", res.StatusCode, string(body))
	}
	if len(seen) != 2 || seen[0] != "repo1.maven.org" || seen[1] != "maven-central-eu.storage-download.googleapis.com" {
		t.Fatalf("unexpected upstream order: %v", seen)
	}
}
