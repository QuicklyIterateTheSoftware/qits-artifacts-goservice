// Package httpkit holds the HTTP pieces every family needs: answers in the
// Java service's shapes, the two 413s, upload and download timeouts, the
// X-Artifacts-Meta-* headers, and the access log.
package httpkit

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/apigen"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// JSON writes v with status as "application/json".
func JSON(w http.ResponseWriter, status int, v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

// Message writes the explorer API's error body: {"message":"<text>"}.
func Message(w http.ResponseWriter, status int, text string) {
	JSON(w, status, map[string]string{"message": text})
}

// Text writes a plain-text answer. The wire families (docs, sboms, daemons,
// content hashes, maven, go) answer errors as one sentence with no newline.
func Text(w http.ResponseWriter, status int, text string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(text)))
	w.WriteHeader(status)
	_, _ = io.WriteString(w, text)
}

// NotImplemented is what a route answers until its family is built: 501
// with a line that names the family.
func NotImplemented(family string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		Message(w, http.StatusNotImplemented, family+": "+r.Method+" "+r.URL.Path+" is not implemented yet")
	})
}

// Close marks the answer as the last one on this connection. Every refusal
// of an upload sets it: the client may still be sending the body.
func Close(w http.ResponseWriter) { w.Header().Set("Connection", "close") }

// TooLargeBare is the first kind of 413: the request is over the global body
// ceiling. No body, and the connection closes.
func TooLargeBare(w http.ResponseWriter) {
	Close(w)
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(http.StatusRequestEntityTooLarge)
}

// CapMessage is the sentence of the second kind of 413: a family's own cap.
// The family writes it in its own error shape (WriteTooLarge for the JSON one).
func CapMessage(limit int64) string {
	return fmt.Sprintf("Upload exceeds the repository type's size cap of %d bytes", limit)
}

// WriteTooLarge is the second kind of 413 in the explorer API's shape:
// {"message":"Upload exceeds the repository type's size cap of <n> bytes"}.
func WriteTooLarge(w http.ResponseWriter, limit int64) {
	Close(w)
	Message(w, http.StatusRequestEntityTooLarge, CapMessage(limit))
}

// ErrCeiling is returned by a body read that passed the global ceiling.
var ErrCeiling = errors.New("httpkit: the request body is over the global ceiling")

// ErrIdle is returned by an upload read when the client sent nothing for the
// idle timeout.
var ErrIdle = errors.New("httpkit: the upload stood still for too long")

// CleanPaths refuses a request whose path, after decoding, holds a NUL
// byte or bytes that are not UTF-8: no name in this store has them, and
// Postgres cannot take them as text.
func CleanPaths(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.IndexByte(r.URL.Path, 0) >= 0 || !utf8.ValidString(r.URL.Path) {
			Text(w, http.StatusBadRequest, "the path holds a NUL byte or bytes that are not UTF-8")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// BodyCeiling refuses a request whose declared length is over limit with the
// bare 413, before any route. A body without a declared length (chunked) is
// counted while it is read: the read that passes limit fails with ErrCeiling.
func BodyCeiling(limit int64, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength > limit {
			TooLargeBare(w)
			return
		}
		if r.Body != nil && r.Body != http.NoBody {
			r.Body = &ceiling{body: r.Body, left: limit}
		}
		next.ServeHTTP(w, r)
	})
}

type ceiling struct {
	body io.ReadCloser
	left int64
}

func (c *ceiling) Read(p []byte) (int, error) {
	if c.left < 0 {
		return 0, ErrCeiling
	}
	n, err := c.body.Read(p)
	c.left -= int64(n)
	if c.left < 0 {
		return n, ErrCeiling
	}
	return n, err
}

func (c *ceiling) Close() error { return c.body.Close() }

// Upload returns the request body as a reader with an idle timeout: a read
// that waits longer than idle for the client fails with ErrIdle. Pass it to
// blobfs (Stage, Write). idle <= 0 means no timeout.
//
// After ErrIdle or any failed upload, answer with Close(w) set: the rest of
// the body is not read.
func Upload(w http.ResponseWriter, r *http.Request, idle time.Duration) io.Reader {
	if idle <= 0 {
		return r.Body
	}
	return &upload{body: r.Body, rc: http.NewResponseController(w), idle: idle}
}

type upload struct {
	body io.Reader
	rc   *http.ResponseController
	idle time.Duration
}

func (u *upload) Read(p []byte) (int, error) {
	// A writer that cannot set deadlines (a test recorder) reads without one.
	_ = u.rc.SetReadDeadline(time.Now().Add(u.idle))
	n, err := u.body.Read(p)
	if err != nil && errors.Is(err, os.ErrDeadlineExceeded) {
		return n, ErrIdle
	}
	return n, err
}

// UploadFailure maps an error of an upload (from blobfs.Stage or Write on an
// Upload reader) to its HTTP answer, for the errors every family shares:
//   - ErrCeiling: the bare 413 is written, done is true.
//   - anything else: done is false and the family answers in its own shape.
//
// It always marks the connection to close.
func UploadFailure(w http.ResponseWriter, err error) (done bool) {
	Close(w)
	if errors.Is(err, ErrCeiling) {
		TooLargeBare(w)
		return true
	}
	return false
}

// MetaPrefix starts every metadata header of a publish.
const MetaPrefix = "X-Artifacts-Meta-"

// Meta is one X-Artifacts-Meta-<key> header.
type Meta struct{ Key, Value string }

// MetaHeaders returns the request's X-Artifacts-Meta-* headers, sorted by
// key. The key is the part after the prefix, in LOWER CASE.
//
// Why lower case: Go's HTTP/1 server rewrites header names
// (X-Artifacts-Meta-git.branch.name arrives as ...-Meta-Git.branch.name) and
// does not keep the client's spelling; HTTP/2 names are lower case on the
// wire anyway. Every platform client sends lower-case keys (git.branch.name,
// git.commit.hash, content.hash), so lower case is the one spelling that is
// the same on both protocols. Compare and store keys in this form only.
//
// The Java rules that hold here too: a header sent twice keeps its first
// value; a blank key is dropped; the keys "mediatype" and "created-at" are the
// server's own and a client's value for them is dropped.
func MetaHeaders(r *http.Request) []Meta {
	var out []Meta
	seen := map[string]bool{}
	for name, values := range r.Header {
		if len(name) <= len(MetaPrefix) || !strings.EqualFold(name[:len(MetaPrefix)], MetaPrefix) || len(values) == 0 {
			continue
		}
		key := strings.ToLower(name[len(MetaPrefix):])
		if strings.TrimSpace(key) == "" || key == "mediatype" || key == "created-at" || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, Meta{Key: key, Value: values[0]})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// The limits of the Java service on publish metadata.
const (
	MaxMetaKeys  = 32
	MaxMetaKey   = 255
	MaxMetaValue = 4000
)

// CheckMeta applies the Java service's limits and returns the sentence of
// the 400, or "" when the metadata is fine.
func CheckMeta(meta []Meta) string {
	for _, m := range meta {
		if len([]rune(m.Key)) > MaxMetaKey {
			return fmt.Sprintf("metadata key longer than %d characters: %s", MaxMetaKey, m.Key)
		}
		if len([]rune(m.Value)) > MaxMetaValue {
			return fmt.Sprintf("metadata value for '%s' longer than %d characters", m.Key, MaxMetaValue)
		}
	}
	if len(meta) > MaxMetaKeys {
		return fmt.Sprintf("more than %d metadata keys", MaxMetaKeys)
	}
	return ""
}

// Segments returns the path's segments as the client sent them, each
// percent-decoded once. An npm scoped name sent as @scope%2fname is one
// segment "@scope/name". Use it instead of splitting r.URL.Path, which has
// already turned %2F into a slash.
func Segments(r *http.Request) []string {
	raw := strings.Trim(r.URL.EscapedPath(), "/")
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, "/")
	for i, p := range parts {
		if decoded, err := urlPathUnescape(p); err == nil {
			parts[i] = decoded
		}
	}
	return parts
}

// AccessLog writes one line per request to out: "<METHOD> <request URI>
// <status>", the format the Java service's user stories read.
func AccessLog(out io.Writer, next http.Handler) http.Handler {
	var mu sync.Mutex
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		uri := r.RequestURI
		defer func() {
			mu.Lock()
			fmt.Fprintf(out, "%s %s %d\n", r.Method, uri, rec.status)
			mu.Unlock()
		}()
		next.ServeHTTP(rec, r)
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (s *statusWriter) WriteHeader(code int) {
	if !s.wrote {
		s.status, s.wrote = code, true
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusWriter) Write(b []byte) (int, error) {
	s.wrote = true
	return s.ResponseWriter.Write(b)
}

func (s *statusWriter) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// Instant writes a time as the Java service does (Instant.toString): UTC,
// ISO-8601, "Z", kept to microseconds, with a fraction of 3 or 6 digits that
// is left out when zero: 2026-01-01T00:00:00Z, 2026-12-08T10:11:12.123456Z.
func Instant(t time.Time) string {
	t = t.UTC().Truncate(time.Microsecond)
	micros := t.Nanosecond() / 1000
	switch {
	case micros == 0:
		return t.Format("2006-01-02T15:04:05Z")
	case micros%1000 == 0:
		return t.Format("2006-01-02T15:04:05.000Z")
	}
	return t.Format("2006-01-02T15:04:05.000000Z")
}

// APIInstant is Instant as the JSON of the generated API.
func APIInstant(t time.Time) apigen.Instant { return apigen.Instant(`"` + Instant(t) + `"`) }

// APIInstantOrNull is null for a time that is not there.
func APIInstantOrNull(t *time.Time) apigen.Instant {
	if t == nil {
		return nil
	}
	return APIInstant(*t)
}
