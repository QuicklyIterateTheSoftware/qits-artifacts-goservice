package oci

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/config"
)

// The tag list of a mirror repository is the upstream's, followed along its
// Link pages, merged with what was pulled through, cached for the TTL, and
// paged by the client's n and last. qits-4354.
func TestOciMirrorTagListMergesUpstreamTags(t *testing.T) {
	cfgBlob := blobOf([]byte(`{"architecture":"amd64","os":"linux"}`))
	layerBlob := randomBlob(t, 256)
	manifest := manifestOf(cfgBlob, layerBlob)

	// failure: "" answers; "500", "garbage", "foreign" break the tag list.
	var failure atomic.Value
	failure.Store("")
	var tokenCalls, tagCalls, otherTagCalls atomic.Int32
	var upstream *httptest.Server
	upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			tokenCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "upstream-tok", "expires_in": 300})
			return
		}
		if r.Header.Get("Authorization") != "Bearer upstream-tok" {
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="registry.test"`, upstream.URL))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v2/library/node/manifests/old":
			w.Header().Set("Content-Type", typeOCIManifest)
			w.Header().Set("Docker-Content-Digest", manifest.digest)
			_, _ = w.Write(manifest.raw)
		case "/v2/library/node/tags/list":
			tagCalls.Add(1)
			switch failure.Load().(string) {
			case "500":
				w.WriteHeader(http.StatusInternalServerError)
				return
			case "garbage":
				_, _ = w.Write([]byte("<html>not json</html>"))
				return
			case "foreign":
				w.Header().Set("Link", `<http://elsewhere.invalid/v2/library/node/tags/list?last=20&n=2>; rel="next"`)
				_, _ = w.Write([]byte(`{"name":"library/node","tags":["18","20"]}`))
				return
			}
			// Three pages: a path Link, then an absolute one, then none.
			switch r.URL.Query().Get("last") {
			case "":
				w.Header().Set("Link", `</v2/library/node/tags/list?last=20&n=2>; rel="next"`)
				_, _ = w.Write([]byte(`{"name":"library/node","tags":["18","20"]}`))
			case "20":
				w.Header().Set("Link", `<`+upstream.URL+`/v2/library/node/tags/list?last=24-alpine&n=2>; rel="next"`)
				_, _ = w.Write([]byte(`{"name":"library/node","tags":["22","24-alpine"]}`))
			case "24-alpine":
				_, _ = w.Write([]byte(`{"name":"library/node","tags":["25"]}`))
			default:
				w.WriteHeader(http.StatusBadRequest)
			}
		case "/v2/library/nothing/tags/list":
			otherTagCalls.Add(1)
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"errors":[{"code":"NAME_UNKNOWN","message":"repository name not known to registry"}]}`))
		default:
			if strings.HasSuffix(r.URL.Path, "/tags/list") {
				otherTagCalls.Add(1)
			}
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(upstream.Close)

	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	env, g := start(t, func(c *config.Config) {
		c.Mirror.OCIEndpointOverride = upstream.URL
		c.Mirror.OCITagListTTL = time.Hour
	})
	g.now = func() time.Time { return now }
	ci, reader := env.Idp.CIRun(t), env.Idp.Agent(t)

	list := func(t *testing.T, path string) (*http.Response, string) {
		t.Helper()
		res, body := do(t, http.MethodGet, env.URL+path, reader, nil)
		if res.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: %d %s", path, res.StatusCode, body)
		}
		return res, strings.TrimSpace(body)
	}

	// A tag the upstream no longer lists, pulled through the mirror earlier.
	if res, body := do(t, http.MethodGet, env.URL+"/v2/hub/node/manifests/old", reader, nil); res.StatusCode != http.StatusOK {
		t.Fatalf("pull hub/node:old: %d %s", res.StatusCode, body)
	}
	tokensBefore := tokenCalls.Load()

	const all = `{"name":"hub/library/node","tags":["18","20","22","24-alpine","25","old"]}`

	t.Run("union of upstream pages and local tags, behind the bearer challenge", func(t *testing.T) {
		res, body := list(t, "/v2/hub/node/tags/list")
		if body != all || res.Header.Get("Link") != "" || !strings.HasPrefix(res.Header.Get("Content-Type"), "application/json") {
			t.Fatalf("tags: %s Link %q", body, res.Header.Get("Link"))
		}
		if tagCalls.Load() != 3 {
			t.Fatalf("upstream tag pages fetched = %d, want 3", tagCalls.Load())
		}
		// The token cached by the manifest pull serves the tag list too.
		if tokenCalls.Load() != tokensBefore {
			t.Fatalf("token calls went from %d to %d", tokensBefore, tokenCalls.Load())
		}
	})

	t.Run("a second request within the TTL does not ask the upstream", func(t *testing.T) {
		if _, body := list(t, "/v2/hub/library/node/tags/list"); body != all {
			t.Fatalf("cached tags: %s", body)
		}
		if tagCalls.Load() != 3 {
			t.Fatalf("upstream tag pages fetched = %d, want 3 (cached)", tagCalls.Load())
		}
	})

	t.Run("the client's n and last page over the merged list", func(t *testing.T) {
		res, body := list(t, "/v2/hub/node/tags/list?n=2")
		if body != `{"name":"hub/library/node","tags":["18","20"]}` || res.Header.Get("Link") != `</v2/hub/library/node/tags/list?last=20&n=2>; rel="next"` {
			t.Fatalf("page 1: %s Link %q", body, res.Header.Get("Link"))
		}
		res, body = list(t, "/v2/hub/library/node/tags/list?last=20&n=3")
		if body != `{"name":"hub/library/node","tags":["22","24-alpine","25"]}` || res.Header.Get("Link") != `</v2/hub/library/node/tags/list?last=25&n=3>; rel="next"` {
			t.Fatalf("page 2: %s Link %q", body, res.Header.Get("Link"))
		}
		res, body = list(t, "/v2/hub/library/node/tags/list?last=25&n=3")
		if body != `{"name":"hub/library/node","tags":["old"]}` || res.Header.Get("Link") != "" {
			t.Fatalf("page 3: %s Link %q", body, res.Header.Get("Link"))
		}
		if res, _ := do(t, http.MethodGet, env.URL+"/v2/hub/node/tags/list?n=x", reader, nil); res.StatusCode != http.StatusBadRequest {
			t.Fatalf("n=x: %d", res.StatusCode)
		}
		if tagCalls.Load() != 3 {
			t.Fatalf("upstream tag pages fetched = %d, want 3 (cached)", tagCalls.Load())
		}
	})

	t.Run("past the TTL the upstream is asked again", func(t *testing.T) {
		now = now.Add(61 * time.Minute)
		if _, body := list(t, "/v2/hub/node/tags/list"); body != all {
			t.Fatalf("refreshed tags: %s", body)
		}
		if tagCalls.Load() != 6 {
			t.Fatalf("upstream tag pages fetched = %d, want 6", tagCalls.Load())
		}
	})

	for _, kind := range []string{"500", "garbage", "foreign"} {
		t.Run("an upstream that fails ("+kind+") answers the local tags and is not cached", func(t *testing.T) {
			now = now.Add(2 * time.Hour)
			failure.Store(kind)
			before := tagCalls.Load()
			if _, body := list(t, "/v2/hub/node/tags/list"); body != `{"name":"hub/library/node","tags":["old"]}` {
				t.Fatalf("tags with a failing upstream: %s", body)
			}
			failure.Store("")
			if _, body := list(t, "/v2/hub/node/tags/list"); body != all {
				t.Fatalf("tags once the upstream is back: %s", body)
			}
			if tagCalls.Load() <= before+1 {
				t.Fatalf("the failure was cached: %d calls before, %d after", before, tagCalls.Load())
			}
		})
	}

	t.Run("an image unknown everywhere answers 200 with an empty list, and the 404 is cached", func(t *testing.T) {
		for range 2 {
			if _, body := list(t, "/v2/hub/nothing/tags/list"); body != `{"name":"hub/library/nothing","tags":[]}` {
				t.Fatalf("unknown image: %s", body)
			}
		}
		if otherTagCalls.Load() != 1 {
			t.Fatalf("upstream asked %d times for the unknown image, want 1", otherTagCalls.Load())
		}
	})

	t.Run("a hosted repository lists only its store", func(t *testing.T) {
		uploadBlob(t, env.URL, "qits/node", ci, cfgBlob)
		uploadBlob(t, env.URL, "qits/node", ci, layerBlob)
		if code, body := putManifest(t, env.URL, "qits/node", "1.0", ci, manifest); code != http.StatusCreated {
			t.Fatalf("push qits/node:1.0: %d %s", code, body)
		}
		before := tagCalls.Load() + otherTagCalls.Load()
		if _, body := list(t, "/v2/qits/node/tags/list"); body != `{"name":"qits/node","tags":["1.0"]}` {
			t.Fatalf("hosted tags: %s", body)
		}
		if _, body := list(t, "/v2/qits/absent/tags/list"); body != `{"name":"qits/absent","tags":[]}` {
			t.Fatalf("hosted absent: %s", body)
		}
		if after := tagCalls.Load() + otherTagCalls.Load(); after != before {
			t.Fatalf("a hosted tag list asked the upstream: %d -> %d", before, after)
		}
	})
}

func TestNextTagsPath(t *testing.T) {
	cases := []struct {
		name, link, base, want string
		fails                  bool
	}{
		{"no link", "", "https://r.test", "", false},
		{"no next", `</v2/a/tags/list?last=x>; rel="prev"`, "https://r.test", "", false},
		{"path", `</v2/a/tags/list?last=x&n=2>; rel="next"`, "https://r.test", "/v2/a/tags/list?last=x&n=2", false},
		{"path below a prefixed base", `</v2/a/tags/list?last=x>; rel="next"`, "http://r.test/mirror", "/v2/a/tags/list?last=x", false},
		{"unquoted rel", `</v2/a/tags/list?last=x>; rel=next`, "https://r.test", "/v2/a/tags/list?last=x", false},
		{"among others", `</v2/a/tags/list?last=a>; rel="prev", </v2/a/tags/list?last=z>; rel="next"`, "https://r.test", "/v2/a/tags/list?last=z", false},
		{"absolute on the upstream", `<https://r.test/v2/a/tags/list?last=x>; rel="next"`, "https://r.test", "/v2/a/tags/list?last=x", false},
		{"absolute below a prefixed base", `<http://r.test/mirror/v2/a/tags/list?last=x>; rel="next"`, "http://r.test/mirror", "/v2/a/tags/list?last=x", false},
		{"relative to the page", `<list?last=x>; rel="next"`, "https://r.test", "/v2/a/tags/list?last=x", false},
		{"another host", `<https://evil.test/v2/a/tags/list?last=x>; rel="next"`, "https://r.test", "", true},
		{"scheme-relative to another host", `<//evil.test/v2/a/tags/list?last=x>; rel="next"`, "https://r.test", "", true},
		{"another scheme", `<http://r.test/v2/a/tags/list?last=x>; rel="next"`, "https://r.test", "", true},
		{"outside a prefixed base", `<http://r.test/other/v2/a/tags/list>; rel="next"`, "http://r.test/mirror", "", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := nextTagsPath(c.link, c.base, "/v2/a/tags/list")
			if (err != nil) != c.fails || got != c.want {
				t.Fatalf("nextTagsPath(%q, %q) = %q, %v; want %q, fails %v", c.link, c.base, got, err, c.want, c.fails)
			}
		})
	}
}
