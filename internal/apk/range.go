package apk

import (
	"net/http"
	"strconv"
	"strings"
)

// parseByteRange evaluates Range and If-Range headers for a file of size bytes
// and strong quoted etag. It returns the half-open byte span [start, end), the
// HTTP status (200 or 206), and ok=false when the range is unsatisfiable (416).
//
// Per RFC 9110 §13.1.5, Range is evaluated only when If-Range is absent or
// matches the strong quoted ETag exactly (never a weak ETag). Non-bytes,
// malformed, inverted, or multi-range headers are ignored and serve 200 OK.
func parseByteRange(h http.Header, size int64, etag string) (start, end int64, status int, ok bool) {
	if v := strings.TrimSpace(h.Get("If-Range")); v != "" && (v != etag || strings.HasPrefix(v, "W/")) {
		return 0, size, http.StatusOK, true
	}
	ranges := h.Values("Range")
	if len(ranges) != 1 {
		return 0, size, http.StatusOK, true
	}
	return byteRange(ranges[0], size)
}

// byteRange reads a single byte-range Range header for a file of size bytes:
// the half-open span [start, end) and the status. Not ok: no byte of it is in
// the file (416). Anything that is not a single byte range is ignored, as RFC
// 9110 allows: the whole file, 200.
func byteRange(header string, size int64) (start, end int64, status int, ok bool) {
	whole := func() (int64, int64, int, bool) { return 0, size, http.StatusOK, true }
	spec, found := strings.CutPrefix(strings.TrimSpace(header), "bytes=")
	first, last, dash := strings.Cut(strings.TrimSpace(spec), "-")
	if !found || !dash {
		return whole()
	}
	number := func(s string) (int64, bool) {
		n, err := strconv.ParseUint(s, 10, 63)
		return int64(n), err == nil
	}
	if first == "" { // the last n bytes
		n, valid := number(last)
		if !valid {
			return whole()
		}
		if n == 0 || size == 0 {
			return 0, 0, 0, false
		}
		return max(0, size-n), size, http.StatusPartialContent, true
	}
	start, valid := number(first)
	if !valid {
		return whole()
	}
	end = size
	if last != "" {
		n, valid := number(last)
		if !valid || n < start {
			return whole()
		}
		if n < size {
			end = n + 1
		}
	}
	if start >= size {
		return 0, 0, 0, false
	}
	return start, end, http.StatusPartialContent, true
}
