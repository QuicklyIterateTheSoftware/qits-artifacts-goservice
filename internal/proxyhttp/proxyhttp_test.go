package proxyhttp

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestBreakerLimitsAndWindow(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	b := NewBreaker(func() time.Time { return now })
	for i := range 3 {
		if !b.Allow("k1") {
			t.Fatalf("attempt %d unexpectedly denied", i+1)
		}
	}
	if b.Allow("k1") {
		t.Fatal("4th attempt inside window should be denied")
	}
	now = now.Add(11 * time.Minute)
	if !b.Allow("k1") {
		t.Fatal("attempt after window expires should be allowed")
	}
}

func TestReadCapped(t *testing.T) {
	got, err := ReadCapped(bytes.NewBufferString("abc"), 3)
	if err != nil || string(got) != "abc" {
		t.Fatalf("got %q, %v", got, err)
	}
	if _, err := ReadCapped(bytes.NewBufferString("abcd"), 3); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("want ErrTooLarge, got %v", err)
	}
}

func TestClientStripsAuthOnCrossHostRedirect(t *testing.T) {
	var seenAuth string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/file", http.StatusFound)
	}))
	defer redirector.Close()

	c := NewClient()
	h := http.Header{"Authorization": []string{"Bearer secret"}}
	res, err := c.Do(context.Background(), http.MethodGet, redirector.URL+"/start", h)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if seenAuth != "" {
		t.Fatalf("cross-host redirect leaked Authorization header: %q", seenAuth)
	}
}

func TestClientSetsDefaultUserAgent(t *testing.T) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Header.Get("User-Agent"))
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := NewClient()
	res, err := c.Do(context.Background(), http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()

	res, err = c.Do(context.Background(), http.MethodGet, srv.URL, http.Header{"User-Agent": []string{"custom-ua/2.0"}})
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()

	if len(seen) != 2 || seen[0] != "qits-artifacts/1.0" || seen[1] != "custom-ua/2.0" {
		t.Fatalf("User-Agent headers = %v, want [qits-artifacts/1.0 custom-ua/2.0]", seen)
	}
}
