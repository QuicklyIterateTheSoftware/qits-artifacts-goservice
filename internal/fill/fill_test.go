package fill

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const path = "maven/maven/org/example/model/1/model.bin"

// data is n bytes that are the same in every run.
func data(n int) []byte {
	out := make([]byte, n)
	_, _ = rand.NewChaCha8([32]byte{1}).Read(out)
	return out
}

func sha(b []byte) Digest {
	sum := sha256.Sum256(b)
	return SHA256(hex.EncodeToString(sum[:]))
}

// upstream is a server whose handler learns the number of each request (from 1).
type upstream struct {
	*httptest.Server
	gets atomic.Int32
}

func newUpstream(t *testing.T, serve func(n int, w http.ResponseWriter, r *http.Request)) *upstream {
	t.Helper()
	u := &upstream{}
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serve(int(u.gets.Add(1)), w, r)
	}))
	t.Cleanup(u.Close)
	return u
}

// content serves b with Range, If-Range and an ETag, as a CDN does.
func content(w http.ResponseWriter, r *http.Request, b []byte, etag string) {
	if etag != "" {
		w.Header().Set("ETag", etag)
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(b))
}

// part sends the headers for all of b, then its first n bytes, and flushes.
func part(w http.ResponseWriter, b []byte, n int, etag string) {
	if etag != "" {
		w.Header().Set("ETag", etag)
	}
	w.Header().Set("Content-Length", fmt.Sprint(len(b)))
	_, _ = w.Write(b[:n])
	_ = http.NewResponseController(w).Flush()
}

func hold(r *http.Request, gate <-chan struct{}) {
	select {
	case <-gate:
	case <-r.Context().Done():
	}
}

// halted serves b with a stop after 200000 bytes, until gate closes: a test
// that wants a failure in the middle of an answer lets the answer begin first.
// A failure before that is a clean 502. Chunked: the answer names no size.
func halted(b []byte, chunked bool, gate <-chan struct{}) func(int, http.ResponseWriter, *http.Request) {
	return func(_ int, w http.ResponseWriter, r *http.Request) {
		if chunked {
			_, _ = w.Write(b[:200000])
			_ = http.NewResponseController(w).Flush()
		} else {
			part(w, b, 200000, "")
		}
		hold(r, gate)
		_, _ = w.Write(b[200000:])
	}
}

func cut() { panic(http.ErrAbortHandler) }

// rig is a Filler behind a real HTTP server.
type rig struct {
	t     *testing.T
	f     *Filler
	files *files.Files
	front *httptest.Server
	spec  Spec
	// opened gets the origin of every blob the front opened, closed one
	// value per blob it closed.
	opened chan Origin
	closed chan struct{}
}

func newRig(t *testing.T, o Options, u *upstream, spec Spec) *rig {
	t.Helper()
	pool := testkit.Database(t)
	if _, err := store.New(pool).EnsureRepository(context.Background(), store.EnsureRepositoryParams{Name: "maven", Type: "MAVEN_PACKAGES"}); err != nil {
		t.Fatal(err)
	}
	if o.Backoff == 0 {
		o.Backoff = time.Millisecond
	}
	stored := &files.Files{Volume: testkit.Volume(t), DB: pool}
	spec.File = files.New{Path: path, Repository: "maven"}
	if spec.MaxBytes == 0 {
		spec.MaxBytes = 1 << 30
	}
	if spec.Get == nil {
		spec.Get = getter(u.URL)
	}
	r := &rig{
		t: t, files: stored, spec: spec, f: New(stored, slog.New(slog.DiscardHandler), o),
		opened: make(chan Origin, 10000), closed: make(chan struct{}, 10000),
	}
	r.front = httptest.NewServer(r)
	t.Cleanup(func() {
		ended, cancel := context.WithCancel(context.Background())
		cancel()
		_ = r.f.Shutdown(ended)
		r.front.Close()
		r.clean()
	})
	return r
}

func getter(url string) Get {
	return func(ctx context.Context, h http.Header) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, err
		}
		req.Header = h
		return http.DefaultClient.Do(req)
	}
}

// ServeHTTP is a family's handler, as the package comment shows it.
func (r *rig) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	blob, err := r.f.Open(req.Context(), r.spec)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer func() {
		blob.Close()
		r.closed <- struct{}{}
	}()
	r.opened <- blob.Origin()
	w.Header().Set("ETag", `"the-etag"`)
	if err := blob.Serve(w, req, time.Minute); err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
	}
}

// clean checks what every test must leave behind: no temp file, no fill, no
// goroutine of this package.
func (r *rig) clean() {
	r.t.Helper()
	entries, err := os.ReadDir(filepath.Join(r.files.Volume.Root(), ".tmp"))
	if err != nil || len(entries) != 0 {
		r.t.Errorf("temp files left behind: %v %v", entries, err)
	}
	r.f.mu.Lock()
	defer r.f.mu.Unlock()
	if len(r.f.flights) != 0 {
		r.t.Errorf("fills left behind: %v", r.f.flights)
	}
	buf := make([]byte, 1<<20)
	buf = buf[:runtime.Stack(buf, true)]
	for g := range strings.SplitSeq(string(buf), "\n\n") {
		if strings.Contains(g, "fill.(*Filler).lead") || strings.Contains(g, "fill.(*Filler).Shutdown") {
			r.t.Errorf("a goroutine is left behind:\n%s", g)
		}
	}
}

// get sends a GET to the front; headers are name, value pairs.
func (r *rig) get(ctx context.Context, headers ...string) *http.Response {
	r.t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.front.URL, nil)
	if err != nil {
		r.t.Fatal(err)
	}
	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	res, err := r.front.Client().Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { res.Body.Close() })
	return res
}

// whole reads a complete answer.
func (r *rig) whole(res *http.Response, status int, want []byte) {
	r.t.Helper()
	got, err := io.ReadAll(res.Body)
	if err != nil || res.StatusCode != status || !bytes.Equal(got, want) {
		r.t.Fatalf("answer: status %d, %d bytes, error %v; want %d and the right %d bytes", res.StatusCode, len(got), err, status, len(want))
	}
}

// broken checks that a client could not complete the answer.
func (r *rig) broken(res *http.Response, size int) {
	r.t.Helper()
	if res.StatusCode != http.StatusOK {
		r.t.Fatalf("status %d, want an answer that has begun", res.StatusCode)
	}
	got, err := io.ReadAll(res.Body)
	if err == nil {
		r.t.Fatalf("the client completed a bad file of %d bytes", len(got))
	}
	if len(got) > size-tailBytes {
		r.t.Fatalf("the client got %d of %d bytes: the last chunk was not withheld", len(got), size)
	}
}

// refused checks for a clean 502.
func (r *rig) refused(res *http.Response, text string) {
	r.t.Helper()
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusBadGateway || !strings.Contains(string(body), text) {
		r.t.Fatalf("status %d %q, want 502 with %q", res.StatusCode, body, text)
	}
}

// stored checks what the store holds once every leader has ended. Nil: nothing.
func (r *rig) stored(want []byte) {
	r.t.Helper()
	r.f.leaders.Wait()
	file, row, err := r.files.Open(context.Background(), path)
	if want == nil {
		if !errors.Is(err, files.ErrNotFound) {
			r.t.Fatalf("something was published: %+v %v", row, err)
		}
		return
	}
	if err != nil {
		r.t.Fatal(err)
	}
	defer file.Close()
	got, err := io.ReadAll(file)
	if err != nil || !bytes.Equal(got, want) || row.SizeBytes != int64(len(want)) || row.Source != files.SourceUpstream {
		r.t.Fatalf("stored %d bytes, error %v, row %+v", len(got), err, row)
	}
}

func TestFirstByteBeforeTheUpstreamIsDone(t *testing.T) {
	b, gate := data(1<<20), make(chan struct{})
	u := newUpstream(t, func(_ int, w http.ResponseWriter, r *http.Request) {
		part(w, b, 1000, "")
		hold(r, gate)
		_, _ = w.Write(b[1000:])
	})
	r := newRig(t, Options{}, u, Spec{Digest: sha(b), Size: UnknownSize})
	res := r.get(t.Context())
	first := make([]byte, 1000)
	if _, err := io.ReadFull(res.Body, first); err != nil || !bytes.Equal(first, b[:1000]) {
		t.Fatalf("the first bytes: %v", err)
	}
	if res.ContentLength != int64(len(b)) || <-r.opened != Fill {
		t.Fatalf("Content-Length %d", res.ContentLength)
	}
	close(gate)
	r.whole(res, 200, b[1000:])
	r.stored(b)

	r.whole(r.get(t.Context()), 200, b)
	r.whole(r.get(t.Context(), "Range", "bytes=5-9"), 206, b[5:10])
	if <-r.opened != Hit || u.gets.Load() != 1 {
		t.Fatalf("%d upstream requests", u.gets.Load())
	}
}

func TestParallelReadersCauseOneUpstreamGet(t *testing.T) {
	b, gate := data(3<<20), make(chan struct{})
	u := newUpstream(t, func(_ int, w http.ResponseWriter, r *http.Request) {
		part(w, b, 1000, "")
		hold(r, gate)
		_, _ = w.Write(b[1000:])
	})
	r := newRig(t, Options{}, u, Spec{Digest: sha(b), Size: int64(len(b))})
	answers := make([]*http.Response, 20)
	var wg sync.WaitGroup
	for i := range answers {
		wg.Go(func() { answers[i] = r.get(t.Context()) })
	}
	wg.Wait() // all have their headers, so all follow the one fill
	close(gate)
	for _, res := range answers {
		wg.Go(func() {
			got, err := io.ReadAll(res.Body)
			if err != nil || !bytes.Equal(got, b) {
				t.Errorf("a reader got %d bytes, %v", len(got), err)
			}
		})
	}
	wg.Wait()
	origins := map[Origin]int{}
	for range answers {
		origins[<-r.opened]++
	}
	if u.gets.Load() != 1 || origins[Fill] != 1 || origins[Join] != 19 {
		t.Fatalf("%d upstream requests, %v", u.gets.Load(), origins)
	}
	r.stored(b)
}

func TestRangeJoinsARunningFill(t *testing.T) {
	b, gate := data(1<<20), make(chan struct{})
	u := newUpstream(t, func(_ int, w http.ResponseWriter, r *http.Request) {
		part(w, b, 1000, "")
		hold(r, gate)
		_, _ = w.Write(b[1000:])
	})
	r := newRig(t, Options{}, u, Spec{Digest: sha(b), Size: UnknownSize})
	res := r.get(t.Context())
	<-r.opened

	// What is there already comes at once.
	there := r.get(t.Context(), "Range", "bytes=100-199")
	r.whole(there, 206, b[100:200])
	if got := there.Header.Get("Content-Range"); got != fmt.Sprintf("bytes 100-199/%d", len(b)) || there.ContentLength != 100 || <-r.opened != Join {
		t.Fatalf("Content-Range %q, Content-Length %d", got, there.ContentLength)
	}
	past := r.get(t.Context(), "Range", fmt.Sprintf("bytes=%d-", len(b)))
	r.whole(past, 416, nil)
	if got := past.Header.Get("Content-Range"); got != fmt.Sprintf("bytes */%d", len(b)) {
		t.Fatalf("Content-Range %q", got)
	}
	<-r.opened

	// What is not there yet is waited for: a span ahead, and the last bytes.
	var wg sync.WaitGroup
	for header, want := range map[string][]byte{"bytes=500000-600000": b[500000:600001], "bytes=-10": b[len(b)-10:]} {
		wg.Go(func() {
			res := r.get(t.Context(), "Range", header)
			if got, err := io.ReadAll(res.Body); err != nil || res.StatusCode != 206 || !bytes.Equal(got, want) {
				t.Errorf("%s: status %d, %d bytes, %v", header, res.StatusCode, len(got), err)
			}
		})
	}
	<-r.opened
	<-r.opened
	close(gate)
	wg.Wait()
	r.whole(res, 200, b)
	if u.gets.Load() != 1 {
		t.Fatalf("%d upstream requests", u.gets.Load())
	}
}

func TestIfRange(t *testing.T) {
	b := data(1000)
	u := newUpstream(t, func(_ int, w http.ResponseWriter, r *http.Request) { content(w, r, b, "") })
	r := newRig(t, Options{}, u, Spec{Digest: sha(b), Size: UnknownSize})
	r.whole(r.get(t.Context(), "Range", "bytes=0-9", "If-Range", `"the-etag"`), 206, b[:10])
	r.whole(r.get(t.Context(), "Range", "bytes=0-9", "If-Range", `"another"`), 200, b)
}

func TestBrokenUpstreamIsResumed(t *testing.T) {
	b := data(2 << 20)
	const etag = `"v1"`
	ranges := make(chan string, 10)
	u := newUpstream(t, func(n int, w http.ResponseWriter, r *http.Request) {
		ranges <- r.Header.Get("Range") + " " + r.Header.Get("If-Range")
		switch n {
		case 1:
			part(w, b, 300000, etag)
			cut()
		case 2:
			w.WriteHeader(http.StatusForbidden) // the signed URL ran out
		case 3:
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			content(w, r, b, etag)
		}
	})
	r := newRig(t, Options{}, u, Spec{Digest: sha(b), Size: UnknownSize})
	r.whole(r.get(t.Context()), 200, b)
	r.stored(b)
	if first, second := <-ranges, <-ranges; first != " " || !strings.HasPrefix(second, "bytes=") || !strings.HasSuffix(second, `- "v1"`) || second == `bytes=0- "v1"` {
		t.Fatalf("asked for %q, then %q", first, second)
	}
	if u.gets.Load() != 4 {
		t.Fatalf("%d upstream requests", u.gets.Load())
	}
}

func TestResumeWithAnUpstreamThatIgnoresRange(t *testing.T) {
	b := data(1 << 20)
	for name, etag := range map[string]string{"etag": `"v1"`, "no etag": ""} {
		t.Run(name, func(t *testing.T) {
			u := newUpstream(t, func(n int, w http.ResponseWriter, _ *http.Request) {
				if n == 1 {
					part(w, b, 300000, etag)
					cut()
				}
				part(w, b, len(b), etag)
			})
			r := newRig(t, Options{}, u, Spec{Digest: sha(b), Size: UnknownSize})
			r.whole(r.get(t.Context()), 200, b)
			r.stored(b)
		})
	}
}

func TestResumeOfChangedContentFails(t *testing.T) {
	old := data(1 << 20)
	same := bytes.Clone(old)
	same[len(same)-1]++
	for name, c := range map[string]struct {
		oldTag, newTag string
		now            []byte
		want           error
	}{
		"another etag":         {`"v1"`, `"v2"`, same, ErrChanged},
		"another size":         {"", "", append(bytes.Clone(old), 1), ErrChanged},
		"only the digest says": {"", "", same, blobfs.ErrDigestMismatch},
	} {
		t.Run(name, func(t *testing.T) {
			gate := make(chan struct{})
			u := newUpstream(t, func(n int, w http.ResponseWriter, r *http.Request) {
				if n == 1 {
					part(w, old, 300000, c.oldTag)
					hold(r, gate)
					cut()
				}
				content(w, r, c.now, c.newTag)
			})
			r := newRig(t, Options{}, u, Spec{Digest: sha(old), Size: UnknownSize})
			res := r.get(t.Context())
			blob, err := r.f.Open(t.Context(), r.spec)
			if err != nil {
				t.Fatal(err)
			}
			defer blob.Close()
			close(gate)
			r.broken(res, len(old))
			if err := blob.wait(t.Context(), int64(len(old))); !errors.Is(err, c.want) {
				t.Fatalf("error %v, want %v", err, c.want)
			}
			r.stored(nil)
		})
	}
}

func TestWrongDigestNeverCompletes(t *testing.T) {
	b := data(1 << 20)
	bad := sha([]byte("something else"))
	run := func(name string, front func(*rig), spec Spec, chunked bool) {
		t.Run(name, func(t *testing.T) {
			gate := make(chan struct{})
			r := newRig(t, Options{}, newUpstream(t, halted(b, chunked, gate)), spec)
			if front != nil {
				front(r)
			}
			res := r.get(t.Context())
			close(gate)
			r.broken(res, len(b))
			r.stored(nil)
		})
	}
	run("size known", nil, Spec{Digest: bad, Size: int64(len(b))}, false)
	run("size not known", nil, Spec{Digest: bad, Size: UnknownSize}, true)
	run("http/2", func(r *rig) {
		r.front.Close()
		r.front = httptest.NewUnstartedServer(r)
		r.front.EnableHTTP2 = true
		r.front.StartTLS()
	}, Spec{Digest: bad, Size: UnknownSize}, true)
	run("git blob", nil, Spec{Digest: GitBlob(strings.Repeat("a", 40)), Size: int64(len(b))}, false)

	t.Run("a small file gets a clean status", func(t *testing.T) {
		small := b[:tailBytes]
		r := newRig(t, Options{}, newUpstream(t, func(_ int, w http.ResponseWriter, r *http.Request) { content(w, r, small, "") }),
			Spec{Digest: bad, Size: UnknownSize})
		r.refused(r.get(t.Context()), "digest mismatch")
		r.stored(nil)
	})
}

func TestWrongSizeNeverCompletes(t *testing.T) {
	b := data(1 << 20)
	t.Run("the upstream says another size", func(t *testing.T) {
		u := newUpstream(t, func(_ int, w http.ResponseWriter, r *http.Request) { content(w, r, b, "") })
		r := newRig(t, Options{}, u, Spec{Digest: sha(b), Size: int64(len(b)) + 1})
		r.refused(r.get(t.Context()), "size mismatch")
		r.stored(nil)
	})
	for name, size := range map[string]int{"the upstream sends less": len(b) + 1, "the upstream sends more": len(b) - 1} {
		t.Run(name, func(t *testing.T) {
			gate := make(chan struct{})
			r := newRig(t, Options{}, newUpstream(t, halted(b, true, gate)), Spec{Digest: sha(b), Size: int64(size)})
			res := r.get(t.Context())
			close(gate)
			r.broken(res, size)
			r.stored(nil)
		})
	}
}

func TestUnknownSize(t *testing.T) {
	for _, n := range []int{0, 1, tailBytes, tailBytes + 1, 1 << 20} {
		b := data(n)
		u := newUpstream(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
			_ = http.NewResponseController(w).Flush()
			_, _ = w.Write(b)
		})
		r := newRig(t, Options{}, u, Spec{Digest: sha(b), Size: UnknownSize})
		r.whole(r.get(t.Context()), 200, b)
		r.stored(b)
	}
}

func TestGitBlob(t *testing.T) {
	b := data(200000)
	sum := sha1.Sum(append(fmt.Appendf(nil, "blob %d\x00", len(b)), b...))
	u := newUpstream(t, func(n int, w http.ResponseWriter, r *http.Request) {
		if n == 1 {
			part(w, b, 100000, "")
			cut()
		}
		content(w, r, b, "")
	})
	r := newRig(t, Options{}, u, Spec{Digest: GitBlob(hex.EncodeToString(sum[:])), Size: int64(len(b))})
	r.whole(r.get(t.Context()), 200, b)
	r.stored(b)
	r.whole(r.get(t.Context()), 200, b)
}

func TestTheFillFinishesWithoutItsClient(t *testing.T) {
	b, gate := data(1<<20), make(chan struct{})
	u := newUpstream(t, func(_ int, w http.ResponseWriter, r *http.Request) {
		part(w, b, 1000, "")
		hold(r, gate)
		_, _ = w.Write(b[1000:])
	})
	r := newRig(t, Options{}, u, Spec{Digest: sha(b), Size: UnknownSize})
	ctx, leave := context.WithCancel(t.Context())
	r.get(ctx)
	leave()
	<-r.closed
	close(gate)
	r.stored(b)
}

func TestAnAbandonedFillEnds(t *testing.T) {
	b := data(1 << 20)
	u := newUpstream(t, func(n int, w http.ResponseWriter, r *http.Request) {
		if n == 1 {
			part(w, b, 1000, "")
			hold(r, nil)
			return
		}
		content(w, r, b, "")
	})
	r := newRig(t, Options{Abandon: time.Millisecond}, u, Spec{Digest: sha(b), Size: UnknownSize})
	ctx, leave := context.WithCancel(t.Context())
	r.get(ctx)
	leave()
	<-r.closed
	r.stored(nil)
	r.whole(r.get(t.Context()), 200, b)
}

func TestAFailureReachesAllAndIsNotRemembered(t *testing.T) {
	b, gate := data(1<<20), make(chan struct{})
	u := newUpstream(t, func(n int, w http.ResponseWriter, r *http.Request) {
		switch n {
		case 1:
			part(w, b, 1000, "")
			hold(r, gate)
			cut()
		case 2:
			w.Header().Set("X-Error-Code", "EntryNotFound")
			w.WriteHeader(http.StatusNotFound)
		default:
			content(w, r, b, "")
		}
	})
	r := newRig(t, Options{}, u, Spec{Digest: sha(b), Size: UnknownSize})
	answers := []*http.Response{r.get(t.Context()), r.get(t.Context()), r.get(t.Context())}
	close(gate)
	for _, res := range answers {
		r.broken(res, len(b))
	}
	r.stored(nil)
	r.whole(r.get(t.Context()), 200, b)
}

func TestUpstreamStatusBeforeTheFirstByte(t *testing.T) {
	for status, requests := range map[int]int32{404: 1, 403: 1, 503: 1 + startRetries} {
		u := newUpstream(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-Error-Code", "Reason")
			w.WriteHeader(status)
		})
		r := newRig(t, Options{}, u, Spec{Digest: sha(nil), Size: UnknownSize})
		_, err := r.f.Open(t.Context(), r.spec)
		var got *StatusError
		if !errors.As(err, &got) || got.Status != status || got.Header.Get("X-Error-Code") != "Reason" || u.gets.Load() != requests {
			t.Fatalf("%d: %v after %d requests", status, err, u.gets.Load())
		}
	}
}

func TestResumesAreBounded(t *testing.T) {
	b, gate := data(1<<20), make(chan struct{})
	u := newUpstream(t, func(_ int, w http.ResponseWriter, r *http.Request) {
		var from int
		if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-", &from); err == nil {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, len(b)-1, len(b)))
			w.Header().Set("Content-Length", fmt.Sprint(len(b)-from))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(b[from : from+1000])
			_ = http.NewResponseController(w).Flush()
			cut()
		}
		part(w, b, 1000, "")
		hold(r, gate)
		cut()
	})
	r := newRig(t, Options{Resumes: 4}, u, Spec{Digest: sha(b), Size: UnknownSize})
	res := r.get(t.Context())
	close(gate)
	r.broken(res, len(b))
	r.stored(nil)
	if u.gets.Load() != 5 {
		t.Fatalf("%d upstream requests, want 1 and 4 resumes", u.gets.Load())
	}
}

func TestSizeLimit(t *testing.T) {
	b := data(1 << 20)
	t.Run("the upstream tells the size", func(t *testing.T) {
		u := newUpstream(t, func(_ int, w http.ResponseWriter, r *http.Request) { content(w, r, b, "") })
		r := newRig(t, Options{}, u, Spec{Digest: sha(b), Size: UnknownSize, MaxBytes: 500000})
		_, err := r.f.Open(t.Context(), r.spec)
		var large *blobfs.TooLargeError
		if !errors.As(err, &large) || large.Limit != 500000 {
			t.Fatalf("error %v", err)
		}
	})
	t.Run("found while streaming", func(t *testing.T) {
		gate := make(chan struct{})
		r := newRig(t, Options{}, newUpstream(t, halted(b, true, gate)), Spec{Digest: sha(b), Size: UnknownSize, MaxBytes: 500000})
		res := r.get(t.Context())
		close(gate)
		r.broken(res, 500000+tailBytes)
		r.stored(nil)
	})
}

func TestIdleUpstream(t *testing.T) {
	b := data(1 << 20)
	t.Run("is resumed", func(t *testing.T) {
		u := newUpstream(t, func(n int, w http.ResponseWriter, r *http.Request) {
			if n == 1 {
				part(w, b, 1000, "")
				hold(r, nil)
				return
			}
			content(w, r, b, "")
		})
		r := newRig(t, Options{Idle: 200 * time.Millisecond}, u, Spec{Digest: sha(b), Size: UnknownSize})
		r.whole(r.get(t.Context()), 200, b)
	})
	t.Run("that never answers is an error", func(t *testing.T) {
		u := newUpstream(t, func(_ int, _ http.ResponseWriter, r *http.Request) { hold(r, nil) })
		r := newRig(t, Options{Idle: 10 * time.Millisecond}, u, Spec{Digest: sha(b), Size: UnknownSize})
		if _, err := r.f.Open(t.Context(), r.spec); !errors.Is(err, ErrIdle) {
			t.Fatalf("error %v", err)
		}
	})
}

func TestAReaderThatLeavesWhileWaiting(t *testing.T) {
	u := newUpstream(t, func(_ int, _ http.ResponseWriter, r *http.Request) { hold(r, nil) })
	r := newRig(t, Options{}, u, Spec{Digest: sha(nil), Size: UnknownSize})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	fl, _, err := r.f.join(r.spec)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.f.awaitStart(ctx, fl); !errors.Is(err, context.Canceled) {
		t.Fatalf("error %v", err)
	}
	r.f.leave(fl)
}

// A write that fails, as on a full disk, reaches the client as an error.
func TestAFailedWriteIsAnError(t *testing.T) {
	b, gate := data(1<<20), make(chan struct{})
	u := newUpstream(t, func(_ int, w http.ResponseWriter, r *http.Request) {
		part(w, b, 1000, "")
		hold(r, gate)
		_, _ = w.Write(b[1000:])
	})
	r := newRig(t, Options{}, u, Spec{Digest: sha(b), Size: UnknownSize})
	res := r.get(t.Context())
	r.f.mu.Lock()
	r.f.flights[path].part.Close()
	r.f.mu.Unlock()
	close(gate)
	r.broken(res, len(b))
	r.stored(nil)
	if u.gets.Load() != 1 {
		t.Fatalf("%d upstream requests: a disk error was retried", u.gets.Load())
	}
}

func TestShutdown(t *testing.T) {
	b := data(1 << 20)
	start := func(t *testing.T) (*rig, chan struct{}) {
		gate := make(chan struct{})
		u := newUpstream(t, func(_ int, w http.ResponseWriter, r *http.Request) {
			part(w, b, 1000, "")
			hold(r, gate)
			_, _ = w.Write(b[1000:])
		})
		return newRig(t, Options{}, u, Spec{Digest: sha(b), Size: UnknownSize}), gate
	}
	t.Run("without readers", func(t *testing.T) {
		r, _ := start(t)
		ctx, leave := context.WithCancel(t.Context())
		r.get(ctx)
		leave()
		<-r.closed
		if err := r.f.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
		r.clean()
		r.stored(nil)
		if _, err := r.f.Open(t.Context(), r.spec); !errors.Is(err, ErrClosed) {
			t.Fatalf("a fill after the shutdown: %v", err)
		}
	})
	t.Run("a reader may finish", func(t *testing.T) {
		r, gate := start(t)
		res := r.get(t.Context())
		over := make(chan error)
		go func() { over <- r.f.Shutdown(context.Background()) }()
		close(gate)
		r.whole(res, 200, b)
		if err := <-over; err != nil {
			t.Fatal(err)
		}
		r.stored(b)
	})
	t.Run("the grace ends", func(t *testing.T) {
		r, _ := start(t)
		res := r.get(t.Context())
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := r.f.Shutdown(ctx); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		r.clean()
		r.broken(res, len(b))
		r.stored(nil)
	})
}

// During a deploy two processes fill the same volume and database.
func TestTwoInstancesOnOneStore(t *testing.T) {
	b, gate, began := data(1<<20), make(chan struct{}), make(chan struct{}, 2)
	u := newUpstream(t, func(_ int, w http.ResponseWriter, r *http.Request) {
		part(w, b, 1000, "")
		began <- struct{}{}
		hold(r, gate)
		_, _ = w.Write(b[1000:])
	})
	one := newRig(t, Options{}, u, Spec{Digest: sha(b), Size: UnknownSize})
	two := newRig(t, Options{}, u, one.spec)
	volume, err := blobfs.Open(one.files.Volume.Root())
	if err != nil {
		t.Fatal(err)
	}
	two.files = &files.Files{Volume: volume.Unsynced(), DB: one.files.DB}
	two.f.files = two.files
	first, second := one.get(t.Context()), two.get(t.Context())
	<-began
	<-began
	close(gate)
	one.whole(first, 200, b)
	two.whole(second, 200, b)
	one.f.leaders.Wait()
	two.stored(b)
	one.stored(b)
	one.whole(one.get(t.Context()), 200, b)
	if u.gets.Load() != 2 {
		t.Fatalf("%d upstream requests", u.gets.Load())
	}
}

// A request that comes while a leader ends finds the fill or the stored file,
// never neither.
func TestNoSecondFetchWhenALeaderEnds(t *testing.T) {
	b := data(100)
	u := newUpstream(t, func(_ int, w http.ResponseWriter, r *http.Request) { content(w, r, b, "") })
	r := newRig(t, Options{}, u, Spec{Digest: sha(b), Size: UnknownSize})
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			for range 20 {
				blob, err := r.f.Open(t.Context(), r.spec)
				if err != nil {
					t.Error(err)
					return
				}
				got := make([]byte, len(b))
				if n, err := blob.readAt(t.Context(), got, 0); n != len(b) || !bytes.Equal(got, b) {
					t.Errorf("%d bytes, %v", n, err)
				}
				blob.Close()
			}
		})
	}
	wg.Wait()
	if u.gets.Load() != 1 {
		t.Fatalf("%d upstream requests", u.gets.Load())
	}
}

// The race itself, step by step: a request looks at the store and misses, the
// leader publishes and ends, and only then the request joins.
func TestALeaderThatFindsTheFileStored(t *testing.T) {
	b := data(100)
	u := newUpstream(t, func(_ int, w http.ResponseWriter, r *http.Request) { content(w, r, b, "") })
	r := newRig(t, Options{}, u, Spec{Digest: sha(b), Size: UnknownSize})
	r.whole(r.get(t.Context()), 200, b)
	r.stored(b)
	fl, _, err := r.f.join(r.spec)
	if err != nil {
		t.Fatal(err)
	}
	found, err := r.f.awaitStart(t.Context(), fl)
	r.f.leave(fl)
	if !found || err != nil || u.gets.Load() != 1 {
		t.Fatalf("found %v, %v, %d upstream requests", found, err, u.gets.Load())
	}
}

func TestWithin(t *testing.T) {
	b := data(100000)
	u := newUpstream(t, func(_ int, w http.ResponseWriter, r *http.Request) { content(w, r, b, "") })
	var calls atomic.Int32
	r := newRig(t, Options{}, u, Spec{Digest: sha(b), Size: UnknownSize, Within: func(ctx context.Context, q *store.Queries) error {
		if _, err := q.GetStoredFile(ctx, path); err != nil {
			return err
		}
		switch calls.Add(1) {
		case 1:
			return errors.New("no")
		case 2:
			panic("a family's mistake")
		}
		return nil
	}})
	// The client has a good file although it could not be stored.
	for range 2 {
		r.whole(r.get(t.Context()), 200, b)
		r.stored(nil)
	}
	r.whole(r.get(t.Context()), 200, b)
	r.stored(b)
}

func TestAPanicInGetIsAnError(t *testing.T) {
	r := newRig(t, Options{}, nil, Spec{Digest: sha(nil), Size: UnknownSize,
		Get: func(context.Context, http.Header) (*http.Response, error) { panic("a family's mistake") }})
	if _, err := r.f.Open(t.Context(), r.spec); err == nil || !strings.Contains(err.Error(), "a family's mistake") {
		t.Fatalf("error %v", err)
	}
}

func TestConflictingDigests(t *testing.T) {
	b, gate := data(100000), make(chan struct{})
	u := newUpstream(t, func(_ int, w http.ResponseWriter, r *http.Request) {
		part(w, b, 1000, "")
		hold(r, gate)
		_, _ = w.Write(b[1000:])
	})
	r := newRig(t, Options{}, u, Spec{Digest: sha(b), Size: UnknownSize})
	res := r.get(t.Context())
	other := r.spec
	other.Digest = sha([]byte("other"))
	for range 2 { // while it is filled, and when it is stored
		if _, err := r.f.Open(t.Context(), other); !errors.Is(err, ErrConflict) {
			t.Fatalf("error %v", err)
		}
		if res != nil {
			close(gate)
			r.whole(res, 200, b)
			r.stored(b)
			res = nil
		}
	}
}

func TestALostFileIsPutBack(t *testing.T) {
	b := data(100000)
	u := newUpstream(t, func(_ int, w http.ResponseWriter, r *http.Request) { content(w, r, b, "") })
	r := newRig(t, Options{}, u, Spec{Digest: sha(b), Size: UnknownSize})
	r.whole(r.get(t.Context()), 200, b)
	r.stored(b)
	if err := r.files.Volume.Delete(path); err != nil {
		t.Fatal(err)
	}
	r.whole(r.get(t.Context()), 200, b)
	r.stored(b)
}

func TestTempSweep(t *testing.T) {
	b, gate := data(1<<20), make(chan struct{})
	u := newUpstream(t, func(_ int, w http.ResponseWriter, r *http.Request) {
		part(w, b, 1000, "")
		hold(r, gate)
		_, _ = w.Write(b[1000:])
	})
	r := newRig(t, Options{}, u, Spec{Digest: sha(b), Size: UnknownSize})
	res := r.get(t.Context())
	// What a crashed process left, a day ago.
	left, err := r.files.Volume.Partial()
	if err != nil {
		t.Fatal(err)
	}
	defer left.Close()
	names, _ := filepath.Glob(filepath.Join(r.files.Volume.Root(), ".tmp", "*"))
	r.f.mu.Lock()
	running := r.f.flights[path].part
	r.f.mu.Unlock()
	old := time.Now().Add(-25 * time.Hour)
	for _, name := range names {
		a, _ := os.Stat(name)
		if a.Size() != running.Size() {
			if err := os.Chtimes(name, old, old); err != nil {
				t.Fatal(err)
			}
		}
	}
	if n, err := r.files.Volume.CleanTemp(24 * time.Hour); n != 1 || err != nil || len(names) != 2 {
		t.Fatalf("removed %d of %v, %v", n, names, err)
	}
	close(gate)
	r.whole(res, 200, b)
	r.stored(b)
}

func TestErrorsShowNoSignedURL(t *testing.T) {
	closed := httptest.NewServer(nil)
	closed.Close()
	r := newRig(t, Options{}, nil, Spec{Digest: sha(nil), Size: UnknownSize, Get: getter(closed.URL + "/file?Signature=secret")})
	_, err := r.f.Open(t.Context(), r.spec)
	if err == nil || strings.Contains(err.Error(), "secret") || !strings.Contains(err.Error(), "/file") {
		t.Fatalf("error %v", err)
	}
}

func TestSpecCheck(t *testing.T) {
	good := Spec{File: files.New{Path: path}, Digest: sha(nil), Size: UnknownSize, MaxBytes: 1, Get: getter("")}
	if err := good.check(); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*Spec){
		"no path":          func(s *Spec) { s.File.Path = "" },
		"no get":           func(s *Spec) { s.Get = nil },
		"no limit":         func(s *Spec) { s.MaxBytes = 0 },
		"no digest":        func(s *Spec) { s.Digest = Digest{} },
		"short digest":     func(s *Spec) { s.Digest = SHA256("abcd") },
		"git without size": func(s *Spec) { s.Digest = GitBlob(strings.Repeat("a", 40)) },
	} {
		s := good
		change(&s)
		if s.check() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestByteRange(t *testing.T) {
	for _, c := range []struct {
		header     string
		size       int64
		start, end int64
		status     int
	}{
		{"", 10, 0, 10, 200},
		{"bytes=0-", 10, 0, 10, 206},
		{"bytes=3-5", 10, 3, 6, 206},
		{"bytes=3-99", 10, 3, 10, 206},
		{"bytes=9-9", 10, 9, 10, 206},
		{"bytes=-3", 10, 7, 10, 206},
		{"bytes=-99", 10, 0, 10, 206},
		{"bytes=10-", 10, 0, 0, 416},
		{"bytes=-0", 10, 0, 0, 416},
		{"bytes=0-", 0, 0, 0, 416},
		{"bytes=5-3", 10, 0, 10, 200},
		{"bytes=1-2,4-5", 10, 0, 10, 200},
		{"bytes=a-b", 10, 0, 10, 200},
		{"bytes=+1-2", 10, 0, 10, 200},
		{"items=1-2", 10, 0, 10, 200},
	} {
		start, end, status, ok := byteRange(c.header, c.size)
		if !ok {
			status = 416
		}
		if start != c.start || end != c.end || status != c.status {
			t.Errorf("%q of %d: %d-%d %d, want %d-%d %d", c.header, c.size, start, end, status, c.start, c.end, c.status)
		}
	}
}
