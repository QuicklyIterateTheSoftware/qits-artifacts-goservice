// Package proxyhttp holds shared HTTP client, capped read, and self-healing
// circuit-breaker helpers for the pull-through proxy caches.
package proxyhttp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"time"
)

// ErrTooLarge indicates an upstream response exceeded its configured byte cap.
var ErrTooLarge = errors.New("proxyhttp: upstream response exceeds size limit")

// Client sends outbound requests to external upstream registries.
type Client struct {
	HTTP *http.Client
}

// NewClient builds a Client with bounded dial/TLS timeouts and a redirect
// policy that caps hops at 5 and drops Authorization on cross-host redirects.
func NewClient() *Client {
	tr := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		MaxIdleConns:          64,
		IdleConnTimeout:       90 * time.Second,
	}
	return &Client{
		HTTP: &http.Client{
			Transport: tr,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 5 {
					return errors.New("stopped after 5 redirects")
				}
				if len(via) > 0 && req.URL.Host != via[0].URL.Host {
					req.Header.Del("Authorization")
				}
				return nil
			},
		},
	}
}

// NewNoRedirectClient is NewClient for a caller that judges every redirect
// itself: it gets the 3xx answer.
func NewNoRedirectClient() *Client {
	c := NewClient()
	c.HTTP.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return c
}

// Do builds and sends an outbound HTTP request. Keeping all upstream
// http.NewRequestWithContext calls here keeps the pact call-guard explicit.
func (c *Client) Do(ctx context.Context, method, targetURL string, headers http.Header) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, targetURL, nil)
	if err != nil {
		return nil, err
	}
	for k, vals := range headers {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", "qits-artifacts/1.0")
	}
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	return hc.Do(req)
}

// ReadCapped reads at most limit bytes from r, returning ErrTooLarge if more
// bytes are present.
func ReadCapped(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%w (%d bytes)", ErrTooLarge, limit)
	}
	return data, nil
}

// Breaker limits repeated self-healing re-fetches for broken cached entries
// (3 attempts within 10 minutes, bounded to 4096 keys).
type Breaker struct {
	mu      sync.Mutex
	window  time.Duration
	maxHits int
	maxKeys int
	now     func() time.Time
	hits    map[string][]time.Time
}

// NewBreaker constructs a self-healing circuit breaker matching Java's
// MavenProxyHealing limits (3 attempts per 10 minutes, max 4096 tracked keys).
func NewBreaker(now func() time.Time) *Breaker {
	if now == nil {
		now = time.Now
	}
	return &Breaker{
		window:  10 * time.Minute,
		maxHits: 3,
		maxKeys: 4096,
		now:     now,
		hits:    make(map[string][]time.Time),
	}
}

// Allow records an attempt for key and reports whether healing may proceed.
func (b *Breaker) Allow(key string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	cutoff := now.Add(-b.window)
	if _, exists := b.hits[key]; !exists && len(b.hits) >= b.maxKeys {
		// Evict expired entries first, then one arbitrary key if still full.
		for k, ts := range b.hits {
			kept := pruneTimes(ts, cutoff)
			if len(kept) == 0 {
				delete(b.hits, k)
			} else {
				b.hits[k] = kept
			}
		}
		if len(b.hits) >= b.maxKeys {
			for k := range b.hits {
				delete(b.hits, k)
				break
			}
		}
	}
	kept := pruneTimes(b.hits[key], cutoff)
	if len(kept) >= b.maxHits {
		b.hits[key] = kept
		return false
	}
	b.hits[key] = append(kept, now)
	return true
}

func pruneTimes(ts []time.Time, cutoff time.Time) []time.Time {
	out := ts[:0]
	for _, t := range ts {
		if t.After(cutoff) {
			out = append(out, t)
		}
	}
	return out
}
