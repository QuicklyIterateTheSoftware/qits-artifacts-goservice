package oci

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

// scratch is where the big test file goes: a real disk, never /tmp.
const scratch = "/home/wohlben/code/qits-worktrees/qits-3560/scratch/oci"

// A listener that notes when the server hands a file to the connection:
// net.TCPConn.ReadFrom with a file is where the kernel's sendfile starts.
type observingListener struct {
	net.Listener
	files *atomic.Int64 // bytes that left as a file
}

func (l observingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &observedConn{TCPConn: c.(*net.TCPConn), files: l.files}, nil
}

type observedConn struct {
	*net.TCPConn
	files *atomic.Int64
}

func (c *observedConn) ReadFrom(r io.Reader) (int64, error) {
	_, isFile := r.(*os.File)
	if lr, ok := r.(*io.LimitedReader); ok {
		_, isFile = lr.R.(*os.File)
	}
	n, err := c.TCPConn.ReadFrom(r)
	if isFile {
		c.files.Add(n)
	}
	return n, err
}

// serveObserved serves the whole service, gate included, on a listener that
// counts the bytes that left as a file.
func serveObserved(t testing.TB, handler http.Handler) (string, *atomic.Int64) {
	t.Helper()
	var files atomic.Int64
	srv := httptest.NewUnstartedServer(handler)
	srv.Listener = observingListener{srv.Listener, &files}
	srv.Start()
	t.Cleanup(srv.Close)
	return srv.URL, &files
}

// A blob GET through the whole chain (gate, CORS, security headers, the
// publish guard, our wrappers, distribution's) hands the file to the
// connection.
func TestABlobGETReachesSendfile(t *testing.T) {
	env, _ := start(t, nil, nil)
	ci := env.Idp.CIRun(t)
	handler, _ := instance(t, env, env.Data)
	url, files := serveObserved(t, handler)
	b := randomBlob(t, 3<<20)
	uploadBlob(t, url, "qits/app", ci, b)
	files.Store(0)

	res, body := do(t, "GET", url+"/v2/qits/app/blobs/"+b.digest, env.Idp.Agent(t), nil)
	if res.StatusCode != 200 || blobOf([]byte(body)).digest != b.digest {
		t.Fatalf("GET: %d, %d bytes", res.StatusCode, len(body))
	}
	// net/http writes the first 512 bytes itself, the rest is the file.
	if files.Load() < 3<<20-512 {
		t.Fatalf("%d of %d bytes left as a file", files.Load(), 3<<20)
	}
	files.Store(0)
	res, body = do(t, "GET", url+"/v2/qits/app/blobs/"+b.digest, env.Idp.Agent(t), nil, "Range: bytes=1048576-2097151")
	if res.StatusCode != 206 || len(body) != 1<<20 || files.Load() < 1<<20-512 {
		t.Fatalf("Range: %d, %d bytes, %d as a file", res.StatusCode, len(body), files.Load())
	}
}

// A 5 GiB blob (a sparse file on the scratch disk) is served with a heap
// that does not grow with it.
func TestALargeBlobIsServedInBoundedMemory(t *testing.T) {
	if testing.Short() {
		t.Skip("reads 5 GiB over loopback")
	}
	if err := os.MkdirAll(scratch, 0o750); err != nil {
		t.Skipf("no scratch directory: %v", err)
	}
	dir, err := os.MkdirTemp(scratch, "sparse-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	env, _ := start(t, nil, nil)
	handler, _ := instance(t, env, dir)
	url, files := serveObserved(t, handler)

	// The file is not hashed on a read, so any digest names it.
	const size = 5 << 30
	hex := strings.Repeat("5", 64)
	data := filepath.Join(dir, "oci/docker/registry/v2/blobs/sha256", hex[:2], hex, "data")
	link := filepath.Join(dir, "oci/docker/registry/v2/repositories/qits/big/_layers/sha256", hex, "link")
	for _, p := range []string{data, link} {
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	f, err := os.Create(data)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if err := os.WriteFile(link, []byte("sha256:"+hex), 0o640); err != nil {
		t.Fatal(err)
	}

	req, _ := http.NewRequest("GET", url+"/v2/qits/big/blobs/sha256:"+hex, nil)
	req.Header.Set("Authorization", "Bearer "+env.Idp.Agent(t))
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 || res.ContentLength != size {
		t.Fatalf("GET: %d, Content-Length %d", res.StatusCode, res.ContentLength)
	}
	// The client reads into one buffer; the peak heap is sampled on the way.
	buf := make([]byte, 1<<20)
	var got int64
	var peak uint64
	for {
		n, err := res.Body.Read(buf)
		got += int64(n)
		if got%(256<<20) < int64(n) {
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			peak = max(peak, m.HeapAlloc)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	runtime.ReadMemStats(&after)
	allocated := after.TotalAlloc - before.TotalAlloc
	t.Logf("%d bytes read, %d left as a file; heap before %d MiB, peak %d MiB; %d MiB allocated in all (client included)",
		got, files.Load(), before.HeapAlloc>>20, peak>>20, allocated>>20)
	if got != size || files.Load() < size-512 {
		t.Fatalf("%d bytes read, %d left as a file, want %d", got, files.Load(), int64(size))
	}
	if peak > before.HeapAlloc+64<<20 || allocated > 256<<20 {
		t.Fatalf("the heap grew with the blob: peak %d MiB over %d MiB, %d MiB allocated", peak>>20, before.HeapAlloc>>20, allocated>>20)
	}
}
