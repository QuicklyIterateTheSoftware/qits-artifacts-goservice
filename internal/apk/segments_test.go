package apk

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

type chunkedReader struct {
	data    []byte
	maxRead int
	eofWith bool
}

func (r *chunkedReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := min(len(p), r.maxRead, len(r.data))
	copy(p, r.data[:n])
	r.data = r.data[n:]
	if len(r.data) == 0 && r.eofWith {
		return n, io.EOF
	}
	return n, nil
}

func hashBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestComputeSegments(t *testing.T) {
	pattern := func(n int) []byte {
		b := make([]byte, n)
		for i := range b {
			b[i] = byte((i*31 + 7) & 0xff)
		}
		return b
	}

	t.Run("single small segment", func(t *testing.T) {
		data := pattern(21)
		segs, err := computeSegments(bytes.NewReader(data), int64(len(data)), DefaultSegmentSize)
		if err != nil {
			t.Fatal(err)
		}
		if len(segs) != 1 || segs[0] != (Segment{Index: 0, Offset: 0, Length: 21, SHA256: hashBytes(data)}) {
			t.Fatalf("got %+v", segs)
		}
	})

	t.Run("exact multiple of segment size", func(t *testing.T) {
		data := pattern(30)
		for _, eofWith := range []bool{false, true} {
			r := &chunkedReader{data: data, maxRead: 7, eofWith: eofWith}
			segs, err := computeSegments(r, 30, 10)
			if err != nil {
				t.Fatalf("eofWith=%v: %v", eofWith, err)
			}
			if len(segs) != 3 {
				t.Fatalf("eofWith=%v: len=%d, want 3", eofWith, len(segs))
			}
			for i := range 3 {
				want := Segment{Index: i, Offset: int64(i * 10), Length: 10, SHA256: hashBytes(data[i*10 : (i+1)*10])}
				if segs[i] != want {
					t.Errorf("eofWith=%v seg[%d]=%+v, want %+v", eofWith, i, segs[i], want)
				}
			}
		}
	})

	t.Run("final partial segment across multiple 64KiB reads", func(t *testing.T) {
		const segSize = 128 << 10 // 128 KiB (2x 64 KiB buffer)
		data := pattern(segSize*2 + 333)
		segs, err := computeSegments(bytes.NewReader(data), int64(len(data)), segSize)
		if err != nil {
			t.Fatal(err)
		}
		if len(segs) != 3 {
			t.Fatalf("len=%d, want 3", len(segs))
		}
		want := []Segment{
			{Index: 0, Offset: 0, Length: segSize, SHA256: hashBytes(data[0:segSize])},
			{Index: 1, Offset: segSize, Length: segSize, SHA256: hashBytes(data[segSize : 2*segSize])},
			{Index: 2, Offset: 2 * segSize, Length: 333, SHA256: hashBytes(data[2*segSize:])},
		}
		for i := range want {
			if segs[i] != want[i] {
				t.Errorf("seg[%d]=%+v, want %+v", i, segs[i], want[i])
			}
		}
	})

	t.Run("size mismatch and invalid parameters", func(t *testing.T) {
		if _, err := computeSegments(bytes.NewReader(pattern(15)), 20, 10); err == nil {
			t.Error("short file accepted")
		}
		if _, err := computeSegments(bytes.NewReader(pattern(25)), 20, 10); err == nil {
			t.Error("long file accepted")
		}
		if _, err := computeSegments(bytes.NewReader(pattern(10)), 10, 0); err == nil {
			t.Error("zero segmentSize accepted")
		}
		if _, err := computeSegments(bytes.NewReader(nil), 0, 10); err == nil {
			t.Error("zero expectedSize accepted")
		}
	})
}

func TestSegmentCacheSingleflightAndEviction(t *testing.T) {
	c := newSegmentCache(10, 2)
	var calls atomic.Int32
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	failOnce := atomic.Bool{}
	failOnce.Store(true)

	c.compute = func(_ *blobfs.Store, row store.ApkFile, _ int64) ([]Segment, error) {
		if row.Sha256 == "transient" && failOnce.Swap(false) {
			return nil, errors.New("boom")
		}
		calls.Add(1)
		if row.Sha256 == "concurrent" {
			select {
			case started <- struct{}{}:
			default:
			}
			<-release
		}
		return []Segment{{Index: 0, Offset: 0, Length: row.SizeBytes, SHA256: row.Sha256}}, nil
	}

	// Transient error is not cached.
	if _, err := c.get(nil, store.ApkFile{Sha256: "transient", SizeBytes: 5}); err == nil {
		t.Fatal("expected error on transient failure")
	}
	segs, err := c.get(nil, store.ApkFile{Sha256: "transient", SizeBytes: 5})
	if err != nil || len(segs) != 1 || segs[0].SHA256 != "transient" {
		t.Fatalf("retry after error: %+v %v", segs, err)
	}

	// Concurrent callers deduplicate via singleflight.
	calls.Store(0)
	const n = 8
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := c.get(nil, store.ApkFile{Sha256: "concurrent", SizeBytes: 10})
			if err != nil {
				errs <- err
				return
			}
			if len(got) != 1 || got[0].SHA256 != "concurrent" {
				errs <- fmt.Errorf("unexpected %+v", got)
			}
		}()
	}
	<-started
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("concurrent calls computed %d times, want 1", got)
	}

	// Subsequent call hits the cache without recomputing.
	if _, err := c.get(nil, store.ApkFile{Sha256: "concurrent", SizeBytes: 10}); err != nil {
		t.Fatal(err)
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("cache hit recomputed: %d", got)
	}

	// Bounded cache evicts oldest untouched entry (limit = 2; entries are [transient, concurrent]).
	if _, err := c.get(nil, store.ApkFile{Sha256: "third", SizeBytes: 12}); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	_, hasTransient := c.entries["transient"]
	_, hasConcurrent := c.entries["concurrent"]
	_, hasThird := c.entries["third"]
	size := len(c.entries)
	c.mu.Unlock()
	if size != 2 || hasTransient || !hasConcurrent || !hasThird {
		t.Errorf("eviction state: size=%d transient=%v concurrent=%v third=%v", size, hasTransient, hasConcurrent, hasThird)
	}
}

func TestLatestSegmentsEndToEndAndMissingFile(t *testing.T) {
	env := start(t, nil, nil)
	ci, agent := env.Idp.CIRun(t), env.Idp.Agent(t)

	// Publish an APK spanning two 10 MiB segments (10 MiB + 17 bytes).
	payload := make([]byte, int(DefaultSegmentSize)+17)
	for i := range payload {
		payload[i] = byte((i*13 + 5) & 0xff)
	}
	wholeHash := hashBytes(payload)

	if res, out := put(t, env, "/segmented-app/1.0", ci, payload, "10", certHex, false); res.StatusCode != 201 {
		t.Fatalf("publish: %d %s", res.StatusCode, out)
	}

	res, out := get(t, env, "GET", "/segmented-app/latest.json", agent)
	if res.StatusCode != 200 {
		t.Fatalf("latest.json: %d %s", res.StatusCode, out)
	}
	var manifest latest
	if err := json.Unmarshal([]byte(out), &manifest); err != nil {
		t.Fatalf("unmarshal latest.json: %v", err)
	}
	if manifest.SegmentSize != DefaultSegmentSize || len(manifest.Segments) != 2 || manifest.SHA256 != wholeHash || manifest.SizeBytes != int64(len(payload)) {
		t.Fatalf("unexpected manifest: segmentSize=%d segments=%d sha256=%s size=%d",
			manifest.SegmentSize, len(manifest.Segments), manifest.SHA256, manifest.SizeBytes)
	}
	if manifest.Segments[0].Offset != 0 || manifest.Segments[0].Length != DefaultSegmentSize ||
		manifest.Segments[1].Offset != DefaultSegmentSize || manifest.Segments[1].Length != 17 {
		t.Fatalf("unexpected segment bounds: %+v", manifest.Segments)
	}

	// Fetch each segment over HTTP Range + If-Range, verify per-segment SHA-256 and reassembled SHA-256.
	var assembled bytes.Buffer
	etag := `"` + manifest.SHA256 + `"`
	for _, seg := range manifest.Segments {
		rng := "bytes=" + strconv.FormatInt(seg.Offset, 10) + "-" + strconv.FormatInt(seg.Offset+seg.Length-1, 10)
		segRes, segBody := doRange(t, env, "GET", "/segmented-app/latest", agent, map[string][]string{
			"Range":    {rng},
			"If-Range": {etag},
		})
		if segRes.StatusCode != 206 {
			t.Fatalf("seg %d status=%d, want 206", seg.Index, segRes.StatusCode)
		}
		if int64(len(segBody)) != seg.Length {
			t.Fatalf("seg %d len=%d, want %d", seg.Index, len(segBody), seg.Length)
		}
		if got := hashBytes([]byte(segBody)); got != seg.SHA256 {
			t.Errorf("seg %d sha256=%s, want %s", seg.Index, got, seg.SHA256)
		}
		assembled.WriteString(segBody)
	}
	if got := hashBytes(assembled.Bytes()); got != manifest.SHA256 {
		t.Errorf("reassembled sha256=%s, want %s", got, manifest.SHA256)
	}

	// Missing bytes on disk for an uncached APK returns 404 from latest.json.
	if res, out := put(t, env, "/missing-bytes/1.0", ci, []byte("short apk"), "1", certHex, false); res.StatusCode != 201 {
		t.Fatalf("publish missing-bytes: %d %s", res.StatusCode, out)
	}
	e, ok, err := Find(t.Context(), env.Pool, Repository, "missing-bytes", "1.0")
	if err != nil || !ok {
		t.Fatalf("Find: %v %v", ok, err)
	}
	if err := os.Remove(filepath.Join(env.Data, e.Path)); err != nil {
		t.Fatal(err)
	}
	if res, _ := get(t, env, "GET", "/missing-bytes/latest.json", agent); res.StatusCode != 404 {
		t.Errorf("latest.json with missing file: status=%d, want 404", res.StatusCode)
	}
}
