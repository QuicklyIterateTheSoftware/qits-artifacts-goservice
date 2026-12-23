package fill

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"testing"
	"time"
)

// zeros is a body of n bytes that no memory holds.
type zeros struct{ left int64 }

func (z *zeros) Read(p []byte) (int, error) {
	if z.left == 0 {
		return 0, io.EOF
	}
	n := min(int64(len(p)), z.left)
	clear(p[:n])
	z.left -= n
	return int(n), nil
}

// The fill of a large file needs one buffer, whatever the size. All that the
// process allocates during it, freed or not, is a small part of the file, so
// the garbage collector's timing does not matter.
//
// 64 MiB by default: 16 times what may be allocated, and it keeps the disk
// writes of every normal run small. QITS_FILL_TEST_BYTES=734003200 runs the
// 700 MiB of a real model.
func TestMemoryIsBounded(t *testing.T) {
	size := int64(64 << 20)
	if v := os.Getenv("QITS_FILL_TEST_BYTES"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		size = n
	}
	const allowance = 4 << 20
	sum := sha256.New()
	_, _ = io.Copy(sum, &zeros{size})

	u := newUpstream(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
		_, _ = io.Copy(w, &zeros{size})
	})
	r := newRig(t, Options{}, u, Spec{Digest: SHA256(hex.EncodeToString(sum.Sum(nil))), Size: size, MaxBytes: size})

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	start := time.Now()
	res := r.get(t.Context())
	n, err := io.Copy(io.Discard, res.Body)
	if err != nil || n != size {
		t.Fatalf("the client got %d bytes, %v", n, err)
	}
	r.f.leaders.Wait()
	runtime.ReadMemStats(&after)
	allocated := after.TotalAlloc - before.TotalAlloc
	t.Logf("%d MiB in %s: allocated %d KiB in all, heap %d KiB before and %d KiB after",
		size>>20, time.Since(start).Round(time.Millisecond), allocated>>10, before.HeapAlloc>>10, after.HeapAlloc>>10)
	if allocated > allowance {
		t.Errorf("allocated %d bytes for a file of %d", allocated, size)
	}
}
