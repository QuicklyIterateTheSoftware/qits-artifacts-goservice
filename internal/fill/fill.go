// Package fill serves a file from upstream while it is being stored: the
// pull-through cache for files too big to store before the first byte goes
// out (qits-4723).
//
// The first request for a file starts one LEADER: a goroutine that fetches
// the file into a temp file on the volume and hashes it on the way. It belongs
// to no request. That request and all others for the file are READERS: they
// follow the growing temp file, each from its own offset, and wait where it
// ends. When the file is complete, the leader publishes it with files.Publish,
// and later requests get the stored file.
//
// What it promises:
//   - No client completes a bad file. The last chunk (tailBytes) goes out only
//     after the digest and the size of the whole file matched. On a mismatch
//     every reader fails, the temp file is removed and nothing is published.
//   - One upstream fetch per file and process. During a deploy two processes
//     may both fetch; files.Publish lets the first one win.
//   - A reader that leaves frees only itself. A leader without any reader goes
//     on for Options.Abandon.
//   - A failure reaches every reader and is not remembered: the next request
//     starts anew.
//   - Memory is one buffer per leader and one per reader, whatever the size.
//
// A family calls Filler.Open and then Blob.Serve:
//
//	blob, err := fills.Open(r.Context(), fill.Spec{
//		File:     files.New{Path: path, Repository: repo},
//		Digest:   fill.SHA256(row.Sha256),
//		Size:     row.Size, // or fill.UnknownSize
//		MaxBytes: limit,
//		Get: func(ctx context.Context, h http.Header) (*http.Response, error) {
//			return upstream.Do(ctx, http.MethodGet, url, h)
//		},
//	})
//	if err != nil {
//		return badGateway(err) // errors.As *fill.StatusError: upstream's answer
//	}
//	defer blob.Close()
//	w.Header().Set("ETag", etag)
//	if err := blob.Serve(w, r, d.Config.DownloadStallTimeout); err != nil {
//		return badGateway(err) // nothing was sent yet
//	}
package fill

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

const (
	// tailBytes is the last chunk: what a reader does not get before the
	// digest matched. A file up to this size is verified before its first
	// byte, so its failure is still a clean status.
	tailBytes = 64 << 10
	// copyBytes is the size of a leader's and of a reader's one buffer.
	copyBytes = 64 << 10
	// publishTimeout bounds the database work of a publish.
	publishTimeout = time.Minute
)

// UnknownSize is Spec.Size when nobody told the size.
const UnknownSize = -1

var (
	// ErrClosed: the process is stopping.
	ErrClosed = errors.New("fill: the service is stopping")
	// ErrAbandoned: no reader was left for Options.Abandon.
	ErrAbandoned = errors.New("fill: given up, nobody was reading any more")
	// ErrIdle: the upstream sent nothing for Options.Idle.
	ErrIdle = errors.New("fill: the upstream stood still")
	// ErrChanged: the upstream has another file than when the fill began.
	ErrChanged = errors.New("fill: the upstream file changed during the fill")
	// ErrConflict: the path is stored, or being filled, with another digest.
	ErrConflict = errors.New("fill: the path holds a file with another digest")
)

// StatusError is an upstream answer that brings no file.
type StatusError struct {
	Status int
	Header http.Header
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("fill: the upstream answered %d", e.Status)
}

// Get asks the upstream for the file with a GET that carries header: it may
// hold Range and If-Range, and always Accept-Encoding. It returns the answer
// as it is; the fill judges the status. It is called again for every resume,
// so it can ask for a new signed URL each time.
//
// ctx is the leader's, not a request's. The answer's body must end with it, as
// net/http's does. Take no value from a request here that ends with it.
type Get func(ctx context.Context, header http.Header) (*http.Response, error)

// Spec is one file to fill.
type Spec struct {
	// File is where the file is stored. Its Path is also the key of the
	// fill. An empty Source means files.SourceUpstream.
	File files.New
	// Digest is what the bytes must hash to: SHA256 or GitBlob.
	Digest Digest
	// Size is the exact size, or UnknownSize; 0 is an empty file. A git blob
	// digest needs the size.
	Size int64
	// MaxBytes is the limit, required. A longer file fails with a
	// *blobfs.TooLargeError, before the first byte when its size is known.
	MaxBytes int64
	Get      Get
	// Within, optional, writes the family's own rows in the transaction that
	// publishes the file. As in files.Publish, it runs only when the path
	// was free. Use its ctx: the request may be over.
	Within func(ctx context.Context, q *store.Queries) error
}

func (s Spec) check() error {
	switch {
	case s.File.Path == "" || s.Get == nil:
		return errors.New("fill: a spec needs a path and a Get")
	case s.MaxBytes <= 0:
		return errors.New("fill: a spec needs a size limit")
	case s.Size < UnknownSize:
		return fmt.Errorf("fill: bad size %d", s.Size)
	}
	return s.Digest.check(s.Size)
}

// Options are the limits of a Filler. A zero field gets its default.
type Options struct {
	// Idle ends an upstream request that brings nothing for this long
	// (20 s). It covers the wait for the headers too. There is no limit on
	// the whole transfer.
	Idle time.Duration
	// Abandon is how long a leader goes on with no reader (30 min).
	Abandon time.Duration
	// Resumes is how many broken upstream requests in a row, each with less
	// than 1 MiB of new bytes, are followed by another (8). Before the first
	// byte it is at most 2, so that a dead upstream fails soon.
	Resumes int
	// Backoff is the wait before the first resume (250 ms). It doubles with
	// each one in a row, up to 20 times itself.
	Backoff time.Duration
}

// Filler runs the fills of a process. Use one for all requests of a family.
type Filler struct {
	files *files.Files
	log   *slog.Logger
	o     Options

	// base is the parent of every leader's context.
	base context.Context
	stop context.CancelCauseFunc
	// leaders counts the running leaders. Add only under mu, while !closed.
	leaders sync.WaitGroup

	// mu guards the fields below and the state of every flight.
	mu      sync.Mutex
	closed  bool
	flights map[string]*flight
}

// New returns a Filler that stores into f.
func New(f *files.Files, log *slog.Logger, o Options) *Filler {
	if o.Idle <= 0 {
		o.Idle = 20 * time.Second
	}
	if o.Abandon <= 0 {
		o.Abandon = 30 * time.Minute
	}
	if o.Resumes <= 0 {
		o.Resumes = 8
	}
	if o.Backoff <= 0 {
		o.Backoff = 250 * time.Millisecond
	}
	base, stop := context.WithCancelCause(context.Background())
	return &Filler{files: f, log: log, o: o, base: base, stop: stop, flights: map[string]*flight{}}
}

// Shutdown ends the fills and returns when no leader is left: every temp file
// is published or removed then. No new fill starts. A leader without readers
// stops at once; one with readers goes on until they leave or ctx ends. A
// publish under way is let finish, also only until ctx ends. The error is
// ctx's, when it cut something short.
//
// Call it after the HTTP server has drained.
func (f *Filler) Shutdown(ctx context.Context) error {
	f.mu.Lock()
	f.closed = true
	for _, fl := range f.flights {
		if fl.readers == 0 {
			fl.cancel(ErrClosed)
		}
	}
	f.mu.Unlock()
	done := make(chan struct{})
	go func() {
		f.leaders.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
	}
	f.stop(ErrClosed)
	<-done
	return ctx.Err()
}

// Origin says where a Blob's bytes come from. It is a word for the log.
type Origin string

const (
	Hit  Origin = "hit"  // the file was stored
	Fill Origin = "fill" // this call started the fill
	Join Origin = "join" // a fill was running
)

// Blob is one reader's view of a file, stored or still being filled. Close it.
type Blob struct {
	origin Origin
	size   int64
	file   *os.File // stored
	f      *Filler
	flight *flight // being filled
	once   sync.Once
}

// Open returns the stored file, or joins the fill of it, or starts one. For a
// fill it returns when the upstream has accepted the request, so an upstream
// that is away or has no such file is an error here. ctx ending frees the
// caller; the fill goes on.
//
// A row whose file is lost counts as not stored: the fill puts the file back.
func (f *Filler) Open(ctx context.Context, s Spec) (*Blob, error) {
	if err := s.check(); err != nil {
		return nil, err
	}
	if s.File.Source == "" {
		s.File.Source = files.SourceUpstream
	}
	for {
		b, err := f.stored(ctx, s)
		if b != nil || err != nil {
			return b, err
		}
		fl, origin, err := f.join(s)
		if err != nil {
			return nil, err
		}
		b = &Blob{origin: origin, f: f, flight: fl}
		found, err := f.awaitStart(ctx, fl)
		if err != nil {
			b.Close()
			return nil, err
		}
		if !found {
			return b, nil
		}
		// Another leader published the file between the look at the store
		// and the join. Look again.
		b.Close()
	}
}

// stored opens the stored file. Nil, nil: there is none.
func (f *Filler) stored(ctx context.Context, s Spec) (*Blob, error) {
	file, row, err := f.files.Open(ctx, s.File.Path)
	if errors.Is(err, files.ErrNotFound) || errors.Is(err, blobfs.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !s.Digest.allows(row.Sha256) {
		file.Close()
		return nil, fmt.Errorf("%w: %q", ErrConflict, row.Path)
	}
	if err := f.files.Touch(ctx, row.Path); err != nil {
		f.log.Warn("fill: the access time was not written", "path", row.Path, "error", err)
	}
	return &Blob{origin: Hit, size: row.SizeBytes, file: file}, nil
}

// join adds a reader to the fill of s, which it starts when there is none.
func (f *Filler) join(s Spec) (*flight, Origin, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil, "", ErrClosed
	}
	if fl := f.flights[s.File.Path]; fl != nil {
		if fl.spec.Digest != s.Digest {
			return nil, "", fmt.Errorf("%w: %q", ErrConflict, s.File.Path)
		}
		fl.readers++
		if fl.abandon != nil {
			fl.abandon.Stop()
			fl.abandon = nil
		}
		return fl, Join, nil
	}
	ctx, cancel := context.WithCancelCause(f.base)
	fl := &flight{spec: s, total: s.Size, readers: 1, cancel: cancel}
	f.flights[s.File.Path] = fl
	f.leaders.Add(1)
	go f.lead(ctx, fl)
	return fl, Fill, nil
}

// leave takes a reader away.
func (f *Filler) leave(fl *flight) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fl.readers--
	if fl.readers > 0 {
		return
	}
	if fl.over {
		fl.closeFile()
		return
	}
	if f.closed {
		fl.cancel(ErrClosed)
		return
	}
	var t *time.Timer
	t = time.AfterFunc(f.o.Abandon, func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		// A reader that came meanwhile has taken the timer away.
		if fl.abandon == t {
			f.forget(fl)
			fl.cancel(ErrAbandoned)
		}
	})
	fl.abandon = t
}

// forget makes the next request start anew. Call it with mu held.
func (f *Filler) forget(fl *flight) {
	if f.flights[fl.spec.File.Path] == fl {
		delete(f.flights, fl.spec.File.Path)
	}
}

// Close ends the reading.
func (b *Blob) Close() error {
	b.once.Do(func() {
		if b.file != nil {
			b.file.Close()
		} else {
			b.f.leave(b.flight)
		}
	})
	return nil
}

// Origin says whether the file was stored, joined or started.
func (b *Blob) Origin() Origin { return b.origin }

// Size is the size of the whole file. It is UnknownSize while a fill runs and
// neither the spec nor the upstream told it.
func (b *Blob) Size() int64 {
	if b.file != nil {
		return b.size
	}
	b.f.mu.Lock()
	defer b.f.mu.Unlock()
	return b.flight.total
}

// readAt reads at off, and waits until there is something to read. It gives
// io.EOF only at the end of a verified file.
func (b *Blob) readAt(ctx context.Context, p []byte, off int64) (int, error) {
	if b.file != nil {
		return b.file.ReadAt(p, off)
	}
	return b.f.readAt(ctx, b.flight, p, off)
}
