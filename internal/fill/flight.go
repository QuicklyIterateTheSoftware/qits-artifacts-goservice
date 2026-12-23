package fill

import (
	"context"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"net/url"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

// flight is one running fill.
type flight struct {
	spec   Spec
	cancel context.CancelCauseFunc // ends the download, not a publish

	// Guarded by Filler.mu.
	readers int
	abandon *time.Timer // runs while there is no reader
	// part is set before started and not changed after. Its bytes below
	// visible may be read without mu.
	part *blobfs.Partial
	// total is the size of the file, or UnknownSize.
	total int64
	// visible is how many bytes the readers may have.
	visible int64
	// started: the upstream accepted the request. found: no fill was
	// needed, the file is stored. verified: digest and size matched, all
	// bytes are visible. err: the fill failed. over: the leader has ended.
	started, found, verified, over bool
	err                            error
	// wake is closed at the next change. Nil while nobody waits.
	wake chan struct{}

	// The leader's own.
	etag    string
	extra   hash.Hash
	resumes int
}

// changed wakes every waiting reader. Call it with Filler.mu held.
func (fl *flight) changed() {
	if fl.wake != nil {
		close(fl.wake)
		fl.wake = nil
	}
}

// next is the channel that the next change closes. Call it with Filler.mu held.
func (fl *flight) next() <-chan struct{} {
	if fl.wake == nil {
		fl.wake = make(chan struct{})
	}
	return fl.wake
}

func (fl *flight) closeFile() {
	if fl.part != nil {
		fl.part.Close()
	}
}

// update changes the state of fl and wakes the readers.
func (f *Filler) update(fl *flight, change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
	fl.changed()
}

// awaitStart waits until the upstream accepted the request. found says that
// the file is stored already.
func (f *Filler) awaitStart(ctx context.Context, fl *flight) (found bool, err error) {
	err = f.await(ctx, fl, func() bool {
		found = fl.found
		return fl.started || found
	})
	return found, err
}

// await waits until ready, which runs with mu held. The failure of the fill
// comes first: a reader of a bad file gets no more of it.
func (f *Filler) await(ctx context.Context, fl *flight, ready func() bool) error {
	for {
		f.mu.Lock()
		if fl.err != nil || ready() {
			defer f.mu.Unlock()
			return fl.err
		}
		wake := fl.next()
		f.mu.Unlock()
		select {
		case <-wake:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (f *Filler) readAt(ctx context.Context, fl *flight, p []byte, off int64) (int, error) {
	var visible int64
	err := f.await(ctx, fl, func() bool {
		visible = fl.visible
		return off < visible || fl.verified
	})
	switch {
	case err != nil:
		return 0, err
	case off >= visible:
		return 0, io.EOF
	}
	if left := visible - off; int64(len(p)) > left {
		p = p[:left]
	}
	return fl.part.ReadAt(p, off)
}

// lead runs one fill from start to end.
func (f *Filler) lead(ctx context.Context, fl *flight) {
	defer f.leaders.Done()
	defer fl.cancel(nil)
	start := time.Now()
	err := safely(func() error { return f.fetch(ctx, fl) })
	log := f.log.With("path", fl.spec.File.Path, "repository", fl.spec.File.Repository)
	switch {
	case err != nil:
		if fl.part != nil {
			fl.part.Discard()
		}
		log.Warn("fill: a file could not be fetched from upstream", "error", err, "resumes", fl.resumes)
	case !fl.found:
		// The readers have all they need. If this fails, only the cache
		// misses the file, and the next request fetches it again.
		if perr := safely(func() error { return f.publish(fl) }); perr != nil {
			log.Error("fill: a fetched file could not be stored", "error", perr)
			break
		}
		log.Info("fill: fetched a file from upstream", "bytes", fl.part.Size(), "resumes", fl.resumes,
			"duration", time.Since(start).Round(time.Millisecond).String())
	}
	f.update(fl, func() {
		// The order matters to nobody but the next request: with the flight
		// gone it finds the stored file, or starts anew.
		f.forget(fl)
		fl.err, fl.over = err, true
		if fl.abandon != nil {
			fl.abandon.Stop()
			fl.abandon = nil
		}
		if fl.readers == 0 {
			fl.closeFile()
		}
	})
}

// safely turns a panic of a family's function into an error: on the leader's
// goroutine it would end the process.
func safely(fn func() error) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("fill: panic: %v\n%s", p, debug.Stack())
		}
	}()
	return fn()
}

// fetch downloads and verifies the file, unless it is stored by now.
func (f *Filler) fetch(ctx context.Context, fl *flight) error {
	// A leader that ended just before this one started has published first
	// and left the map after. So this look finds its file.
	stored, err := f.stored(ctx, fl.spec)
	if err != nil {
		return err
	}
	if stored != nil {
		stored.Close()
		f.update(fl, func() { fl.found = true })
		return nil
	}
	part, err := f.files.Volume.Partial()
	if err != nil {
		return err
	}
	f.update(fl, func() { fl.part = part })
	fl.extra = fl.spec.Digest.extra(fl.spec.Size)
	if err := f.download(ctx, fl); err != nil {
		return err
	}
	if err := fl.spec.Digest.verify(part.SHA256(), fl.extra); err != nil {
		return err
	}
	f.update(fl, func() {
		fl.total, fl.visible, fl.verified = part.Size(), part.Size(), true
	})
	return nil
}

func (f *Filler) publish(fl *flight) error {
	temp, err := fl.part.Finish()
	if err != nil {
		fl.part.Discard()
		return err
	}
	defer temp.Discard()
	ctx, cancel := context.WithTimeout(f.base, publishTimeout)
	defer cancel()
	var within func(*store.Queries) error
	if fl.spec.Within != nil {
		within = func(q *store.Queries) error { return fl.spec.Within(ctx, q) }
	}
	outcome, _, err := f.files.Publish(ctx, temp, fl.spec.File, within)
	if err == nil && outcome == files.Different {
		err = ErrConflict
	}
	return err
}

const (
	// startRetries is how often a request is repeated before the first byte.
	startRetries = 2
	// progressBytes is what a request must bring for its end not to count.
	progressBytes = 1 << 20
	backoffMax    = 20 // times Options.Backoff
)

// permanent wraps an error that another request would not mend.
type permanent struct{ error }

func (p permanent) Unwrap() error { return p.error }

// download appends the whole file to the temp file, over as many upstream
// requests as it takes.
func (f *Filler) download(ctx context.Context, fl *flight) error {
	failures, wait := 0, f.o.Backoff
	for {
		before := fl.part.Size()
		err := f.request(ctx, fl)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		var stop permanent
		if errors.As(err, &stop) {
			return stop.error
		}
		if fl.part.Size()-before >= progressBytes {
			failures, wait = 0, f.o.Backoff
		}
		failures++
		allowed := f.o.Resumes
		if fl.part.Size() == 0 {
			allowed = min(allowed, startRetries)
		}
		if failures > allowed {
			return fmt.Errorf("fill: gave up after %d upstream requests in a row: %w", failures, err)
		}
		fl.resumes++
		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return context.Cause(ctx)
		}
		wait = min(2*wait, backoffMax*f.o.Backoff)
	}
}

// request sends one upstream request for what is missing and appends its
// body. Nil: the file is complete.
func (f *Filler) request(ctx context.Context, fl *flight) (err error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	idle := time.AfterFunc(f.o.Idle, func() { cancel(ErrIdle) })
	defer idle.Stop()
	// broken explains a failed call: the idle timeout, the end of the
	// leader, or the upstream.
	broken := func(err error) error {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		return withoutQuery(err)
	}

	from := fl.part.Size()
	// Without this net/http asks for gzip and unpacks it, and the offsets
	// and the size are no longer the file's.
	header := http.Header{"Accept-Encoding": {"identity"}}
	if from > 0 {
		header.Set("Range", fmt.Sprintf("bytes=%d-", from))
		// If-Range needs a strong validator.
		if fl.etag != "" && !strings.HasPrefix(fl.etag, "W/") {
			header.Set("If-Range", fl.etag)
		}
	}
	res, err := fl.spec.Get(ctx, header)
	if err != nil {
		return broken(err)
	}
	defer res.Body.Close()

	at, err := place(res, from)
	if err != nil {
		return err
	}
	if err := f.accept(fl, res, from, at); err != nil {
		return err
	}
	if at.complete {
		return nil
	}

	buf := make([]byte, copyBytes)
	// An upstream that ignores Range starts at 0 again: pass over what is
	// here already. The digest tells whether it was the same.
	for skip := from - at.start; skip > 0; {
		idle.Reset(f.o.Idle)
		n, err := res.Body.Read(buf[:min(skip, copyBytes)])
		skip -= int64(n)
		if err != nil && skip > 0 {
			return broken(err)
		}
	}
	for fl.total < 0 || fl.part.Size() < fl.total {
		p := buf
		if fl.total >= 0 {
			p = buf[:min(fl.total-fl.part.Size(), copyBytes)]
		}
		idle.Reset(f.o.Idle)
		n, err := res.Body.Read(p)
		idle.Stop()
		if n > 0 {
			if err := f.take(fl, p[:n]); err != nil {
				return permanent{err}
			}
		}
		switch {
		case err == io.EOF && res.StatusCode == http.StatusOK && at.total < 0 && fl.total >= 0 && fl.part.Size() < fl.total:
			// The upstream named no size and ended its body cleanly.
			return permanent{fmt.Errorf("%w: got %d bytes, want %d", blobfs.ErrSizeMismatch, fl.part.Size(), fl.total)}
		case err == io.EOF && fl.total < 0:
			return nil
		case err == io.EOF && fl.part.Size() < fl.total:
			return io.ErrUnexpectedEOF
		case err != nil && err != io.EOF:
			return broken(err)
		}
	}
	return nil
}

// take stores a chunk and shows the readers what they may have by now.
func (f *Filler) take(fl *flight, chunk []byte) error {
	if fl.part.Size()+int64(len(chunk)) > fl.spec.MaxBytes {
		return &blobfs.TooLargeError{Limit: fl.spec.MaxBytes}
	}
	if _, err := fl.part.Write(chunk); err != nil {
		return err
	}
	if fl.extra != nil {
		fl.extra.Write(chunk)
	}
	visible := fl.part.Size() - tailBytes
	if fl.total >= 0 {
		visible = min(fl.part.Size(), fl.total-tailBytes)
	}
	if visible > fl.visible {
		f.update(fl, func() { fl.visible = visible })
	}
	return nil
}

// placed says what part of the file an answer brings.
type placed struct {
	start    int64
	total    int64 // UnknownSize: the answer does not tell
	complete bool  // nothing is missing
}

// place reads the status and the range of an answer to a request from from.
func place(res *http.Response, from int64) (placed, error) {
	switch res.StatusCode {
	case http.StatusOK:
		return placed{total: max(res.ContentLength, UnknownSize)}, nil
	case http.StatusPartialContent:
		start, total, ok := contentRange(res.Header.Get("Content-Range"))
		if !ok || start > from {
			return placed{}, permanent{fmt.Errorf("fill: the upstream answered bytes from %d with Content-Range %q",
				from, res.Header.Get("Content-Range"))}
		}
		return placed{start: start, total: total}, nil
	case http.StatusRequestedRangeNotSatisfiable:
		// The connection broke just after the last byte.
		if raw, ok := strings.CutPrefix(res.Header.Get("Content-Range"), "bytes */"); ok && from > 0 && raw == strconv.FormatInt(from, 10) {
			return placed{start: from, total: from, complete: true}, nil
		}
	}
	err := &StatusError{Status: res.StatusCode, Header: res.Header}
	switch s := res.StatusCode; {
	case s >= 500, s == http.StatusTooManyRequests, s == http.StatusRequestTimeout,
		// A signed URL ran out: Get asks for a new one.
		from > 0 && (s == http.StatusUnauthorized || s == http.StatusForbidden):
		return placed{}, err
	}
	return placed{}, permanent{err}
}

// contentRange parses "bytes 5-9/10" and "bytes 5-9/*".
func contentRange(v string) (start, total int64, ok bool) {
	v, ok = strings.CutPrefix(v, "bytes ")
	span, size, ok2 := strings.Cut(v, "/")
	first, _, ok3 := strings.Cut(span, "-")
	if !ok || !ok2 || !ok3 {
		return 0, 0, false
	}
	start, err := strconv.ParseInt(first, 10, 64)
	if err != nil || start < 0 {
		return 0, 0, false
	}
	if size == "*" {
		return start, UnknownSize, true
	}
	total, err = strconv.ParseInt(size, 10, 64)
	return start, total, err == nil && total > start
}

// accept checks that an answer belongs to the file this fill is about, and
// tells the readers that it has started.
func (f *Filler) accept(fl *flight, res *http.Response, from int64, at placed) error {
	etag := res.Header.Get("ETag")
	if from == 0 {
		fl.etag = etag
	} else if fl.etag != "" && etag != "" && strings.TrimPrefix(etag, "W/") != strings.TrimPrefix(fl.etag, "W/") {
		return permanent{fmt.Errorf("%w: ETag %s, then %s", ErrChanged, fl.etag, etag)}
	}
	total := fl.total
	if at.total >= 0 {
		switch {
		case total < 0:
			total = at.total
		case total != at.total && fl.spec.Size >= 0:
			return permanent{fmt.Errorf("%w: the upstream has %d bytes, want %d", blobfs.ErrSizeMismatch, at.total, total)}
		case total != at.total:
			return permanent{fmt.Errorf("%w: %d bytes, then %d", ErrChanged, total, at.total)}
		}
	}
	if total > fl.spec.MaxBytes {
		return permanent{&blobfs.TooLargeError{Limit: fl.spec.MaxBytes}}
	}
	if total != fl.total || !fl.started {
		f.update(fl, func() { fl.total, fl.started = total, true })
	}
	return nil
}

// withoutQuery takes the query out of the URL in a net/http error: a signed
// URL is a credential, and the error goes into the log.
func withoutQuery(err error) error {
	var ue *url.Error
	if !errors.As(err, &ue) {
		return err
	}
	shown, _, _ := strings.Cut(ue.URL, "?")
	return fmt.Errorf("%s %q: %w", ue.Op, shown, ue.Err)
}
