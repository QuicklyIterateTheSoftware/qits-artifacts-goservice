package httpkit

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A real HTTP/1.1 request with the client's own spelling of the header names.
// It returns the status line and the headers of the answer.
func rawRequest(t *testing.T, addr, request string) string {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.WriteString(conn, request); err != nil {
		t.Fatal(err)
	}
	res, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	var head bytes.Buffer
	head.WriteString(res.Proto + " " + res.Status + "\r\n")
	if res.Close {
		head.WriteString("Connection: close\r\n")
	}
	res.Header.Write(&head)
	return head.String() + "\r\n" + string(body)
}

func TestMetaHeadersAreLowerCaseOnTheWire(t *testing.T) {
	var got []Meta
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = MetaHeaders(r) }))
	defer srv.Close()
	rawRequest(t, srv.Listener.Addr().String(), "PUT /x HTTP/1.1\r\nHost: x\r\nConnection: close\r\nContent-Length: 0\r\n"+
		"X-Artifacts-Meta-git.branch.name: main\r\n"+
		"x-artifacts-meta-content.hash: abc\r\n"+
		"X-ARTIFACTS-META-Qits.Path: a/b.png\r\n"+
		"X-Artifacts-Meta-git.branch.name: second\r\n"+
		"X-Artifacts-Meta-mediatype: text/evil\r\n"+
		"X-Artifacts-Meta-created-at: 2020\r\n"+
		"X-Artifacts-Meta-: blank\r\n"+
		"X-Artifacts-Other: no\r\n\r\n")
	want := []Meta{{"content.hash", "abc"}, {"git.branch.name", "main"}, {"qits.path", "a/b.png"}}
	if len(got) != len(want) {
		t.Fatalf("meta: %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("meta[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestCheckMeta(t *testing.T) {
	if s := CheckMeta([]Meta{{"a", "b"}}); s != "" {
		t.Errorf("fine metadata refused: %s", s)
	}
	if s := CheckMeta([]Meta{{strings.Repeat("k", 256), "v"}}); !strings.HasPrefix(s, "metadata key longer than 255 characters: kkk") {
		t.Errorf("long key: %q", s)
	}
	if s := CheckMeta([]Meta{{"k", strings.Repeat("v", 4001)}}); s != "metadata value for 'k' longer than 4000 characters" {
		t.Errorf("long value: %q", s)
	}
	if s := CheckMeta(make([]Meta, 33)); s != "more than 32 metadata keys" {
		t.Errorf("many keys: %q", s)
	}
}

// The first kind of 413: a declared length over the ceiling is refused
// before the route, with no body, and the connection closes.
func TestBodyCeilingRefusesADeclaredLength(t *testing.T) {
	reached := false
	srv := httptest.NewServer(BodyCeiling(10, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { reached = true })))
	defer srv.Close()
	out := rawRequest(t, srv.Listener.Addr().String(), "PUT /x HTTP/1.1\r\nHost: x\r\nContent-Length: 11\r\n\r\n")
	if !strings.HasPrefix(out, "HTTP/1.1 413 ") || !strings.Contains(out, "Connection: close") || !strings.HasSuffix(out, "\r\n\r\n") {
		t.Fatalf("answer:\n%s", out)
	}
	if reached {
		t.Fatal("the route was reached")
	}
}

// A chunked body has no declared length: the read that passes the ceiling
// fails, and UploadFailure answers the same bare 413.
func TestBodyCeilingCountsAChunkedBody(t *testing.T) {
	srv := httptest.NewServer(BodyCeiling(10, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := io.Copy(io.Discard, Upload(w, r, time.Second))
		if !errors.Is(err, ErrCeiling) {
			t.Errorf("read error: %v", err)
		}
		if !UploadFailure(w, err) {
			t.Error("the ceiling was not answered")
		}
	})))
	defer srv.Close()
	req, _ := http.NewRequest("PUT", srv.URL, io.MultiReader(strings.NewReader("12345"), strings.NewReader("678901")))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != 413 || len(body) != 0 || !res.Close {
		t.Fatalf("answer: %d %q close=%v", res.StatusCode, body, res.Close)
	}
}

// The second kind of 413 has a body, so a client can tell the two apart.
func TestWriteTooLargeHasABody(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteTooLarge(rec, 26214400)
	if rec.Code != 413 || rec.Body.String() != `{"message":"Upload exceeds the repository type's size cap of 26214400 bytes"}` || rec.Header().Get("Connection") != "close" {
		t.Fatalf("answer: %d %s %v", rec.Code, rec.Body, rec.Header())
	}
}

// An upload that stands still ends with ErrIdle after the idle timeout.
func TestUploadIdleTimeout(t *testing.T) {
	result := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := io.Copy(io.Discard, Upload(w, r, 150*time.Millisecond))
		result <- err
		Close(w)
		Text(w, http.StatusBadRequest, "the upload stream failed: idle")
	}))
	defer srv.Close()
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// Half a body, then silence.
	io.WriteString(conn, "PUT /x HTTP/1.1\r\nHost: x\r\nContent-Length: 100\r\n\r\nhalf")
	select {
	case err := <-result:
		if !errors.Is(err, ErrIdle) {
			t.Fatalf("read error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the idle upload was not ended")
	}
	out, _ := io.ReadAll(conn)
	if !strings.HasPrefix(string(out), "HTTP/1.1 400 ") || !strings.Contains(string(out), "Connection: close") {
		t.Fatalf("answer:\n%s", out)
	}
}

func tempFile(t *testing.T, size int) *os.File {
	t.Helper()
	path := filepath.Join(t.TempDir(), "blob")
	if err := os.WriteFile(path, bytes.Repeat([]byte("0123456789abcdef"), size/16), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

// A file goes out whole, also through wrapping writers and in several
// chunks; HEAD gets the length and no body.
func TestSendFile(t *testing.T) {
	const size = 9 << 20 // more than two chunks
	srv := httptest.NewServer(AccessLog(io.Discard, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f := tempFile(t, size)
		w.Header().Set("ETag", `"x"`)
		if err := SendFile(w, r, http.StatusOK, f, size, time.Minute); err != nil {
			t.Errorf("send: %v", err)
		}
	})))
	defer srv.Close()
	res, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	n, _ := io.Copy(io.Discard, res.Body)
	if res.StatusCode != 200 || n != size || res.ContentLength != size || res.Header.Get("Content-Type") != "application/octet-stream" || res.Header.Get("ETag") != `"x"` {
		t.Fatalf("GET: %d, %d bytes, %v", res.StatusCode, n, res.Header)
	}
	head, err := http.Head(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if head.ContentLength != size {
		t.Fatalf("HEAD length %d", head.ContentLength)
	}
}

// A client that takes nothing loses the connection after the stall timeout;
// the handler does not hang.
func TestSendFileStallTimeout(t *testing.T) {
	const size = 64 << 20
	// The file is written before the clock below starts: on a loaded
	// machine writing 64 MiB took most of the 20 s (qits-4027).
	f := tempFile(t, size)
	done := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		done <- SendFile(w, r, http.StatusOK, f, size, 200*time.Millisecond)
	}))
	defer srv.Close()
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	io.WriteString(conn, "GET / HTTP/1.1\r\nHost: x\r\n\r\n") // and never read
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("the whole file went to a client that reads nothing")
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the stalled download was not ended")
	}
}

func TestAccessLogLine(t *testing.T) {
	var log bytes.Buffer
	srv := httptest.NewServer(AccessLog(&log, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		Message(w, http.StatusNotFound, "no")
	})))
	defer srv.Close()
	res, err := http.Get(srv.URL + "/artifacts/api/repositories?x=1")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if log.String() != "GET /artifacts/api/repositories?x=1 404\n" {
		t.Fatalf("line: %q", log.String())
	}
}

func TestSegmentsKeepAnEscapedSlashInsideOneSegment(t *testing.T) {
	r := httptest.NewRequest("GET", "/artifacts/npm/npm/@scope%2fname/-/name-1.0.0.tgz", nil)
	got := Segments(r)
	want := []string{"artifacts", "npm", "npm", "@scope/name", "-", "name-1.0.0.tgz"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("segments: %q", got)
	}
}

func TestTextAndNotImplemented(t *testing.T) {
	rec := httptest.NewRecorder()
	Text(rec, 404, "not a route this maven repository serves: /x")
	if rec.Code != 404 || rec.Header().Get("Content-Type") != "text/plain; charset=utf-8" || rec.Body.String() != "not a route this maven repository serves: /x" {
		t.Fatalf("text: %d %v %q", rec.Code, rec.Header(), rec.Body)
	}
	rec = httptest.NewRecorder()
	NotImplemented("maven").ServeHTTP(rec, httptest.NewRequest("GET", "/artifacts/maven/x", nil))
	if rec.Code != 501 || !strings.Contains(rec.Body.String(), "maven") {
		t.Fatalf("stub: %d %s", rec.Code, rec.Body)
	}
}

func TestInstantIsWrittenAsJavaDoes(t *testing.T) {
	for want, in := range map[string]time.Time{
		"2026-01-01T00:00:00Z":        time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		"2026-12-08T10:11:12.120Z":    time.Date(2026, 12, 8, 10, 11, 12, 120_000_000, time.UTC),
		"2026-12-08T10:11:12.123456Z": time.Date(2026, 12, 8, 10, 11, 12, 123_456_789, time.UTC),
		"2026-12-08T09:11:12Z":        time.Date(2026, 12, 8, 10, 11, 12, 0, time.FixedZone("CET", 3600)),
	} {
		if got := Instant(in); got != want {
			t.Errorf("Instant(%v) = %s, want %s", in, got, want)
		}
	}
}
