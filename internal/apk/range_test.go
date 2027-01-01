package apk

import (
	"net/http"
	"strconv"
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

func doRange(t *testing.T, env *testkit.Env, method, path, bearer string, headers map[string][]string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, env.URL+Mount+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	for k, vals := range headers {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
	return env.Do(t, req)
}

func TestRangeRequests(t *testing.T) {
	env := start(t, nil, nil)
	ci, agent := env.Idp.CIRun(t), env.Idp.Agent(t)
	body := "0123456789abcdefghijABCDEFGHIJ" // 30 bytes
	digest := sha(body)
	etag := `"` + digest + `"`
	size := len(body)

	if res, out := put(t, env, "/range-app/1.0", ci, []byte(body), "42", certHex, false); res.StatusCode != 201 {
		t.Fatalf("publish: %d %s", res.StatusCode, out)
	}

	routes := []string{"/range-app/1.0", "/range-app/latest"}
	for _, route := range routes {
		t.Run(route, func(t *testing.T) {
			// Full download without Range.
			res, out := doRange(t, env, "GET", route, agent, nil)
			if res.StatusCode != 200 || out != body || res.Header.Get("Accept-Ranges") != "bytes" ||
				res.Header.Get("ETag") != etag || res.Header.Get("Content-Range") != "" ||
				res.Header.Get("Content-Length") != strconv.Itoa(size) {
				t.Errorf("full GET: status=%d len=%d accept=%q etag=%q cr=%q cl=%q",
					res.StatusCode, len(out), res.Header.Get("Accept-Ranges"), res.Header.Get("ETag"),
					res.Header.Get("Content-Range"), res.Header.Get("Content-Length"))
			}

			// Satisfiable single ranges (206).
			for _, tc := range []struct {
				name       string
				method     string
				headers    map[string][]string
				wantCR     string
				wantBody   string
				wantLength int
			}{
				{
					name: "first 10 bytes", method: "GET",
					headers: map[string][]string{"Range": {"bytes=0-9"}},
					wantCR:  "bytes 0-9/30", wantBody: body[0:10], wantLength: 10,
				},
				{
					name: "middle slice", method: "GET",
					headers: map[string][]string{"Range": {"bytes=10-19"}},
					wantCR:  "bytes 10-19/30", wantBody: body[10:20], wantLength: 10,
				},
				{
					name: "final single byte", method: "GET",
					headers: map[string][]string{"Range": {"bytes=29-29"}},
					wantCR:  "bytes 29-29/30", wantBody: body[29:30], wantLength: 1,
				},
				{
					name: "open-ended range", method: "GET",
					headers: map[string][]string{"Range": {"bytes=20-"}},
					wantCR:  "bytes 20-29/30", wantBody: body[20:30], wantLength: 10,
				},
				{
					name: "clamped upper bound", method: "GET",
					headers: map[string][]string{"Range": {"bytes=25-999"}},
					wantCR:  "bytes 25-29/30", wantBody: body[25:30], wantLength: 5,
				},
				{
					name: "suffix range", method: "GET",
					headers: map[string][]string{"Range": {"bytes=-7"}},
					wantCR:  "bytes 23-29/30", wantBody: body[23:30], wantLength: 7,
				},
				{
					name: "suffix larger than file", method: "GET",
					headers: map[string][]string{"Range": {"bytes=-100"}},
					wantCR:  "bytes 0-29/30", wantBody: body, wantLength: 30,
				},
				{
					name: "If-Range strong match", method: "GET",
					headers: map[string][]string{"Range": {"bytes=5-14"}, "If-Range": {etag}},
					wantCR:  "bytes 5-14/30", wantBody: body[5:15], wantLength: 10,
				},
				{
					name: "HEAD with Range", method: "HEAD",
					headers: map[string][]string{"Range": {"bytes=5-14"}, "If-Range": {etag}},
					wantCR:  "bytes 5-14/30", wantBody: "", wantLength: 10,
				},
			} {
				res, out := doRange(t, env, tc.method, route, agent, tc.headers)
				if res.StatusCode != 206 {
					t.Errorf("%s: status=%d, want 206", tc.name, res.StatusCode)
					continue
				}
				if out != tc.wantBody {
					t.Errorf("%s: body=%q, want %q", tc.name, out, tc.wantBody)
				}
				if got := res.Header.Get("Content-Range"); got != tc.wantCR {
					t.Errorf("%s: Content-Range=%q, want %q", tc.name, got, tc.wantCR)
				}
				if got := res.Header.Get("Content-Length"); got != strconv.Itoa(tc.wantLength) {
					t.Errorf("%s: Content-Length=%q, want %d", tc.name, got, tc.wantLength)
				}
				if got := res.Header.Get("Accept-Ranges"); got != "bytes" {
					t.Errorf("%s: Accept-Ranges=%q, want bytes", tc.name, got)
				}
				if got := res.Header.Get("ETag"); got != etag {
					t.Errorf("%s: ETag=%q, want %q", tc.name, got, etag)
				}
				if got := res.Header.Get("Content-Type"); got != ContentType {
					t.Errorf("%s: Content-Type=%q, want %q", tc.name, got, ContentType)
				}
			}

			// Ignored Range or mismatched If-Range -> 200 full file.
			for _, tc := range []struct {
				name    string
				headers map[string][]string
			}{
				{"If-Range mismatch", map[string][]string{"Range": {"bytes=0-9"}, "If-Range": {`"0000000000000000000000000000000000000000000000000000000000000000"`}}},
				{"If-Range mismatch overrides unsatisfiable Range", map[string][]string{"Range": {"bytes=999-"}, "If-Range": {`"other"`}}},
				{"If-Range weak ETag", map[string][]string{"Range": {"bytes=0-9"}, "If-Range": {"W/" + etag}}},
				{"If-Range unquoted digest", map[string][]string{"Range": {"bytes=0-9"}, "If-Range": {digest}}},
				{"If-Range HTTP date", map[string][]string{"Range": {"bytes=0-9"}, "If-Range": {"Wed, 21 Oct 2015 07:28:00 GMT"}}},
				{"non-bytes unit", map[string][]string{"Range": {"items=0-9"}}},
				{"malformed no dash", map[string][]string{"Range": {"bytes=10"}}},
				{"malformed empty bounds", map[string][]string{"Range": {"bytes=-"}}},
				{"malformed non-numeric", map[string][]string{"Range": {"bytes=a-b"}}},
				{"inverted range", map[string][]string{"Range": {"bytes=15-10"}}},
				{"multi-range", map[string][]string{"Range": {"bytes=0-4, 10-14"}}},
				{"duplicate Range headers", map[string][]string{"Range": {"bytes=0-4", "bytes=10-14"}}},
			} {
				res, out := doRange(t, env, "GET", route, agent, tc.headers)
				if res.StatusCode != 200 || out != body || res.Header.Get("Content-Range") != "" ||
					res.Header.Get("Accept-Ranges") != "bytes" || res.Header.Get("Content-Length") != strconv.Itoa(size) {
					t.Errorf("%s: status=%d len=%d cr=%q accept=%q cl=%q",
						tc.name, res.StatusCode, len(out), res.Header.Get("Content-Range"),
						res.Header.Get("Accept-Ranges"), res.Header.Get("Content-Length"))
				}
			}

			// Unsatisfiable ranges -> 416.
			for _, tc := range []struct {
				name   string
				method string
				rng    string
			}{
				{"start equals size", "GET", "bytes=30-"},
				{"start beyond size", "GET", "bytes=999999-"},
				{"zero suffix", "GET", "bytes=-0"},
				{"HEAD unsatisfiable", "HEAD", "bytes=30-40"},
			} {
				res, out := doRange(t, env, tc.method, route, agent, map[string][]string{"Range": {tc.rng}})
				if res.StatusCode != 416 || out != "" || res.Header.Get("Content-Range") != "bytes */30" ||
					res.Header.Get("Content-Length") != "0" || res.Header.Get("Accept-Ranges") != "bytes" ||
					res.Header.Get("ETag") != etag || res.Header.Get("Content-Disposition") != "" {
					t.Errorf("%s: status=%d body=%q cr=%q cl=%q accept=%q etag=%q cd=%q",
						tc.name, res.StatusCode, out, res.Header.Get("Content-Range"),
						res.Header.Get("Content-Length"), res.Header.Get("Accept-Ranges"),
						res.Header.Get("ETag"), res.Header.Get("Content-Disposition"))
				}
			}
		})
	}
}

func TestByteRangeEmptyFile(t *testing.T) {
	for _, hdr := range []string{"bytes=0-0", "bytes=0-", "bytes=-5", "bytes=-0"} {
		if _, _, _, ok := byteRange(hdr, 0); ok {
			t.Errorf("byteRange(%q, 0) returned ok=true, want false (416)", hdr)
		}
	}
	if start, end, status, ok := byteRange("", 0); !ok || status != 200 || start != 0 || end != 0 {
		t.Errorf("byteRange(\"\", 0) = (%d, %d, %d, %v), want (0, 0, 200, true)", start, end, status, ok)
	}
}
