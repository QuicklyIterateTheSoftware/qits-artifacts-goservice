package fill

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
)

// Serve answers a GET with the file: 200, or 206 or 416 for a request with a
// single Range. Set the family's headers (ETag, Content-Type) before it;
// If-Range is compared with that ETag. HEAD and If-None-Match are the
// caller's. stall is the download stall timeout, as in httpkit.SendFile.
//
// It waits for the first byte of the answer. An error means that nothing was
// sent, and the caller answers. When the fill fails later, Serve panics with
// http.ErrAbortHandler: net/http then cuts the connection, the only way to
// tell the client that the file is not complete.
//
// A Range that ends before the last chunk of the file can complete before the
// digest is known. Such a client has a part, never a whole file.
func (b *Blob) Serve(w http.ResponseWriter, r *http.Request, stall time.Duration) error {
	ctx := r.Context()
	size := b.Size()
	if size < 0 {
		// A small file is complete by its first byte, and has a size then.
		if err := b.wait(ctx, 0); err != nil {
			return err
		}
		size = b.Size()
	}

	h := w.Header()
	status, start, end := http.StatusOK, int64(0), size
	if size >= 0 {
		h.Set("Accept-Ranges", "bytes")
		if v := r.Header.Get("If-Range"); v == "" || v == h.Get("ETag") && !strings.HasPrefix(v, "W/") {
			var ok bool
			start, end, status, ok = byteRange(r.Header.Get("Range"), size)
			if !ok {
				h.Set("Content-Range", "bytes */"+strconv.FormatInt(size, 10))
				h.Set("Content-Length", "0")
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return nil
			}
		}
	}
	if err := b.wait(ctx, start); err != nil {
		h.Del("Accept-Ranges")
		return err
	}
	if status == http.StatusPartialContent {
		h.Set("Content-Range", "bytes "+strconv.FormatInt(start, 10)+"-"+strconv.FormatInt(end-1, 10)+"/"+strconv.FormatInt(size, 10))
	}

	if b.file != nil {
		if _, err := b.file.Seek(start, io.SeekStart); err != nil {
			return err
		}
		// An error is a client that left, or a short answer that net/http
		// ends by closing the connection.
		_ = httpkit.SendFile(w, r, status, b.file, end-start, stall)
		return nil
	}
	if h.Get("Content-Type") == "" {
		h.Set("Content-Type", "application/octet-stream")
	}
	if size >= 0 {
		h.Set("Content-Length", strconv.FormatInt(end-start, 10))
	}
	w.WriteHeader(status)
	b.follow(ctx, w, start, end, stall)
	return nil
}

// follow copies the bytes from start to end (UnknownSize: to the end of the
// file) as they come.
func (b *Blob) follow(ctx context.Context, w http.ResponseWriter, start, end int64, stall time.Duration) {
	rc := http.NewResponseController(w)
	// send puts one chunk on the wire: the next may take a while. The
	// deadline is for the client only, so it does not run during that wait.
	send := func(p []byte) error {
		if stall > 0 {
			_ = rc.SetWriteDeadline(time.Now().Add(stall))
			defer func() { _ = rc.SetWriteDeadline(time.Time{}) }()
		}
		if _, err := w.Write(p); err != nil {
			return err
		}
		if err := rc.Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
			return err
		}
		return nil
	}
	buf := make([]byte, copyBytes)
	for off := start; end < 0 || off < end; {
		p := buf
		if end >= 0 {
			p = buf[:min(end-off, copyBytes)]
		}
		n, err := b.readAt(ctx, p, off)
		if n > 0 {
			if send(p[:n]) != nil {
				return // the client left, or stood still
			}
			off += int64(n)
			continue
		}
		if err == io.EOF && end < 0 {
			return
		}
		if ctx.Err() != nil {
			return // the client left
		}
		panic(http.ErrAbortHandler)
	}
}

// wait blocks until the byte at off is there, or the file is verified.
func (b *Blob) wait(ctx context.Context, off int64) error {
	if b.file != nil {
		return nil
	}
	return b.f.await(ctx, b.flight, func() bool { return off < b.flight.visible || b.flight.verified })
}

// byteRange reads a Range header for a file of size bytes: the half-open
// span and the status. Not ok: no byte of it is in the file (416). What is no
// single byte range is ignored, as RFC 9110 allows: the whole file, 200.
func byteRange(header string, size int64) (start, end int64, status int, ok bool) {
	whole := func() (int64, int64, int, bool) { return 0, size, http.StatusOK, true }
	spec, found := strings.CutPrefix(header, "bytes=")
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
