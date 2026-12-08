package httpkit

import (
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"time"
)

func urlPathUnescape(s string) (string, error) { return url.PathUnescape(s) }

// sendChunk is how much of a file goes out under one write deadline.
const sendChunk = 4 << 20

// SendFile writes status, the headers already set on w, Content-Length and
// then the file, from the file's current position, size bytes long. Memory is
// bounded whatever the size: on a plain connection the kernel copies the
// bytes (sendfile); on TLS they go through one small buffer.
//
// stall is the download stall timeout: a client that takes nothing for that
// long loses the connection. stall <= 0 means none. A HEAD request gets the
// headers only.
//
// The Java service knows no Range and no conditional request on any route,
// so this does not either; a family that wants them uses http.ServeContent.
//
// An error means the client went away or stood still; the answer is already
// started, so there is nothing left to send. Log it at most.
func SendFile(w http.ResponseWriter, r *http.Request, status int, f *os.File, size int64, stall time.Duration) error {
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	w.WriteHeader(status)
	if r.Method == http.MethodHead || size == 0 {
		return nil
	}
	rc := http.NewResponseController(w)
	dst := readerFrom(w)
	if stall > 0 {
		defer func() { _ = rc.SetWriteDeadline(time.Time{}) }()
	}
	for left := size; left > 0; {
		n := min(left, sendChunk)
		if stall > 0 {
			_ = rc.SetWriteDeadline(time.Now().Add(stall))
		}
		sent, err := io.CopyN(dst, f, n)
		left -= sent
		if err != nil {
			return err
		}
	}
	return nil
}

// readerFrom finds the writer that can take a file without a copy through
// user space. Middleware wraps the ResponseWriter (metrics, CORS, the access
// log) and hides the server's io.ReaderFrom; their Unwrap leads back to it.
// The status and headers are written before this is used, so the wrappers
// have seen them.
func readerFrom(w http.ResponseWriter) io.Writer {
	for cur := w; ; {
		if _, ok := cur.(io.ReaderFrom); ok {
			return cur
		}
		u, ok := cur.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return w
		}
		cur = u.Unwrap()
	}
}
