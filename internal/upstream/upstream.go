// Package upstream reads from the Java artifact service that this Go
// service replaces. It exists only for the migration (copy-on-read): when a
// read misses locally, the family asks the Java service for the same path
// with the caller's credential, serves the answer and stores it.
//
// Writes never go upstream: the package sends only GET and HEAD, without a
// body. To remove the migration, delete this package and its call sites.
package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
)

// Header marks an answer that came from the Java service:
// "X-Qits-Upstream: java".
const Header = "X-Qits-Upstream"

const (
	headerValue = "java"
	// callerName goes upstream as X-Qits-Caller and as User-Agent.
	callerName = "qits-artifacts-goservice"
	// maxErrorBody is how much of an error answer's body is kept.
	maxErrorBody = 64 << 10
	// defaultStall is the default of Client.StallTimeout.
	defaultStall = time.Minute
)

var (
	// ErrOff: no Java origin is configured. Every method of a nil *Client
	// or of a Client without an origin returns it (or false for Enabled and
	// Exists), so a family can call without checking.
	ErrOff = errors.New("upstream: no Java origin is configured")
	// ErrNotFound: the Java service answered 404 (or 410). A plain miss:
	// the family answers its own 404.
	ErrNotFound = errors.New("upstream: the Java service does not have it")
	// ErrUnreachable: no answer (dial, TLS, timeout before headers, reset).
	// The family answers 502.
	ErrUnreachable = errors.New("upstream: the Java service did not answer")
	// ErrBroken: the body ended early, did not match its Content-Length, or
	// failed the digest the caller named. Nothing was stored.
	ErrBroken = errors.New("upstream: the Java service sent a broken body")
	// ErrServed: Relay sent the whole body to the client, and commit failed.
	// The answer is complete: write nothing more to w. The file is not
	// stored; the next read of the path copies it again.
	ErrServed = errors.New("upstream: the body was served but not stored")

	errNoStore = errors.New("upstream: the client has no store to stage bodies in")
)

// StatusError: the Java service answered with a status that is neither
// success nor a miss (401, 403, 5xx, a 3xx). Body holds at most 64 KiB of
// the answer's body.
type StatusError struct {
	Status int
	Header http.Header
	Body   []byte
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("upstream: the Java service answered %d", e.Status)
}

// Client talks to the Java service. The zero value and nil are "off".
type Client struct {
	// Origin is scheme://host[:port], with no path and no trailing slash.
	// "" is off.
	Origin string
	// HTTP sends the requests. The default has no overall timeout (bodies
	// are large), a 10 s dial timeout and a 30 s response-header timeout.
	// Redirects are never followed, also with a client set here.
	HTTP *http.Client
	// Store is where bodies are staged. Fetch and Relay need it.
	Store *blobfs.Store
	// Log defaults to slog.Default().
	Log *slog.Logger
	// StallTimeout: give up when the Java service sends nothing for this
	// long (default 1 minute). The same limit applies to each write to the
	// client in Relay.
	StallTimeout time.Duration
}

// New checks origin and returns a Client. The origin must be http or https
// with a host, and must not have a path, a query, a fragment or user info.
// An origin of "" returns (nil, nil): off.
func New(origin string, store *blobfs.Store, log *slog.Logger) (*Client, error) {
	if origin == "" {
		return nil, nil
	}
	u, err := url.Parse(origin)
	if err != nil {
		return nil, fmt.Errorf("upstream: origin %q: %w", origin, err)
	}
	switch {
	case u.Scheme != "http" && u.Scheme != "https":
		return nil, fmt.Errorf("upstream: origin %q: the scheme must be http or https", origin)
	case u.Hostname() == "":
		return nil, fmt.Errorf("upstream: origin %q: no host", origin)
	case u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.User != nil:
		return nil, fmt.Errorf("upstream: origin %q: only scheme://host[:port] is allowed, with no trailing slash", origin)
	}
	return &Client{Origin: origin, Store: store, Log: log}, nil
}

// Enabled reports whether a Java origin is configured. A nil Client is off.
func (c *Client) Enabled() bool { return c != nil && c.Origin != "" }

// Caller is whose credential goes upstream.
type Caller struct{ Authorization string }

// CallerOf takes the credential of the request being served: its
// Authorization header, which the service's gate has already turned into
// "Bearer <JWT>".
func CallerOf(r *http.Request) Caller {
	return Caller{Authorization: r.Header.Get("Authorization")}
}

// Exists asks the Java service whether path is there, with a HEAD. path is
// the escaped request path with its query
// ("/artifacts/maven/maven/a/b/1.0/b-1.0.pom"); it must start with "/",
// else Exists returns an error.
//
// 2xx: true and the answer's headers. 404 or 410: false, nil, nil. Off:
// false, nil, nil. That is not an error: with no upstream, absent locally
// is absent. Anything else is an error (*StatusError, ErrUnreachable or the
// ctx error), so a caller can fail closed instead of treating an artifact
// as absent.
func (c *Client) Exists(ctx context.Context, who Caller, path string) (bool, http.Header, error) {
	if !c.Enabled() {
		return false, nil, nil
	}
	a, err := c.send(ctx, http.MethodHead, who, path, nil)
	if err != nil {
		return false, nil, err
	}
	defer a.close()
	if !a.success() {
		if err := a.failure(); !errors.Is(err, ErrNotFound) {
			return false, nil, err
		}
		return false, nil, nil
	}
	return true, a.resp.Header, nil
}

// Fetched is a body copied from the Java service into a temp file on the
// volume: complete, fsynced and hashed, not yet visible.
type Fetched struct {
	// Temp: commit it to the family's path, or Discard it.
	Temp *blobfs.Temp
	// Header holds the Java answer's headers (Content-Type, ETag,
	// Docker-Content-Digest, Last-Modified, ...).
	Header http.Header
	// Status is 200.
	Status int
}

// Fetch GETs path and stages the whole body before it returns: store first,
// then serve from disk. Use it for small files, for checks that need the
// bytes or the digest, and for a later backfill (a Caller with the
// service's own bearer). The caller must Commit or Discard Fetched.Temp.
//
// o is passed to blobfs.Stage (MaxBytes, Hashes, SHA256, ...). When the
// answer has a Content-Length, it must equal the bytes read, else the error
// is ErrBroken. A *blobfs.TooLargeError and blobfs.ErrDigestMismatch come
// back wrapped, so errors.As and errors.Is work; a digest or size mismatch
// is also ErrBroken. Only a 200 is success. Off: ErrOff. On any error
// nothing is left on the volume.
func (c *Client) Fetch(ctx context.Context, who Caller, path string, o blobfs.WriteOptions) (*Fetched, error) {
	if !c.Enabled() {
		return nil, ErrOff
	}
	if c.Store == nil {
		return nil, errNoStore
	}
	a, err := c.send(ctx, http.MethodGet, who, path, nil)
	if err != nil {
		return nil, err
	}
	defer a.close()
	if err := a.checkGet(o); err != nil {
		return nil, err
	}
	temp, err := c.Store.Stage(a.ctx, a.body, o)
	if err == nil {
		err = a.checkLength()
	} else {
		err = a.stageError(ctx, err)
	}
	if err != nil {
		if temp != nil {
			temp.Discard()
		}
		return nil, err
	}
	return &Fetched{Temp: temp, Header: a.resp.Header, Status: a.resp.StatusCode}, nil
}

// defaultJSONBytes is the cap of GetJSON when the caller names none.
const defaultJSONBytes = 1 << 20

// GetJSON GETs path with "Accept: application/json" and decodes the body
// into v. Use it for a small JSON document of the Java API; nothing is
// staged on the volume, so it needs no Store.
//
// The body is held in memory: maxBytes bounds it (1 MiB when zero or less).
// A longer body is a *blobfs.TooLargeError. Only a 200 is success: 404 is
// ErrNotFound, another status a *StatusError. A body that ends early, does
// not match its Content-Length or is not the JSON that v takes is ErrBroken.
// Off: ErrOff.
func (c *Client) GetJSON(ctx context.Context, who Caller, path string, maxBytes int64, v any) error {
	if !c.Enabled() {
		return ErrOff
	}
	if maxBytes <= 0 {
		maxBytes = defaultJSONBytes
	}
	a, err := c.send(ctx, http.MethodGet, who, path, []string{"application/json"})
	if err != nil {
		return err
	}
	defer a.close()
	if err := a.checkGet(blobfs.WriteOptions{MaxBytes: maxBytes}); err != nil {
		return err
	}
	raw, err := io.ReadAll(io.LimitReader(a.body, maxBytes+1))
	switch {
	case err != nil && ctx.Err() != nil:
		return fmt.Errorf("upstream: %w", ctx.Err())
	case err != nil && a.watch.fired.Load():
		return fmt.Errorf("%w: nothing arrived for %s", ErrBroken, a.watch.limit)
	case err != nil:
		return fmt.Errorf("%w: %v", ErrBroken, err)
	case int64(len(raw)) > maxBytes:
		return fmt.Errorf("upstream: %w", &blobfs.TooLargeError{Limit: maxBytes})
	}
	if err := a.checkLength(); err != nil {
		return err
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("%w: not the expected JSON: %v", ErrBroken, err)
	}
	return nil
}

// relayHeaders are the answer headers that Relay always copies to the
// client.
var relayHeaders = []string{
	"Content-Type",
	"Content-Length",
	"ETag",
	"Last-Modified",
	"Cache-Control",
	"Docker-Content-Digest",
	"Docker-Distribution-Api-Version",
	"Content-Encoding",
}

// Relay GETs path and streams the body to w while it stages it, so the
// client gets the first bytes at once (a large image layer). The credential
// and the Accept header come from r; no other header of r goes upstream, so
// a Range or a condition of the caller is ignored and the answer is the
// whole file.
//
// Before the body, Relay copies the Java answer's status (200) and these
// headers to w: Content-Type, Content-Length, ETag, Last-Modified,
// Cache-Control, Docker-Content-Digest, Docker-Distribution-Api-Version,
// Content-Encoding, plus every header named in extra. It also sets Header
// ("X-Qits-Upstream: java").
//
// For a HEAD request r it sends the headers only, stores nothing, does not
// call commit and returns nil.
//
// When the body is staged complete and all of it went to the client, Relay
// calls commit. commit moves the temp file into the family's layout and
// writes its metadata. An error from commit is logged and returned as
// ErrServed, but the client already has its bytes: the caller must not
// write to w then. Relay
// discards the temp file after commit returns (Discard does nothing after a
// successful Commit).
//
// Failures before anything was written to w return an error (ErrOff,
// ErrNotFound, *StatusError, ErrUnreachable, a *blobfs.TooLargeError when
// the Content-Length is over o.MaxBytes, or the ctx error). Then Relay has
// written nothing to w, and the family answers in its own shape.
//
// Failures after the status was written cannot be reported as a status any
// more: a broken or stalled body, a failed check of o, or a client that
// went away. Then Relay discards the temp file, does not call commit, and
// aborts the response with panic(http.ErrAbortHandler), so the client sees
// a failed transfer and not a short success. net/http recovers that panic
// quietly; do not recover it in the handler. Relay holds the last byte of
// the body back until the staged file passed every check, so a body that
// fails its digest never looks complete to the client.
//
// Each write to w must finish within StallTimeout. Relay sets and then
// clears the write deadline of the response, which replaces the server's
// WriteTimeout for this response.
func (c *Client) Relay(w http.ResponseWriter, r *http.Request, path string, o blobfs.WriteOptions, extra []string, commit func(*Fetched) error) error {
	if !c.Enabled() {
		return ErrOff
	}
	head := r.Method == http.MethodHead
	if !head && r.Method != http.MethodGet {
		return fmt.Errorf("upstream: relay of a %s request: only GET and HEAD go upstream", r.Method)
	}
	if !head && c.Store == nil {
		return errNoStore
	}
	ctx := r.Context()
	a, err := c.send(ctx, r.Method, CallerOf(r), path, r.Header.Values("Accept"))
	if err != nil {
		return err
	}
	defer a.close()

	if head {
		if !a.success() {
			return a.failure()
		}
		copyHeaders(w.Header(), a.resp.Header, extra)
		w.WriteHeader(a.resp.StatusCode)
		return nil
	}
	if err := a.checkGet(o); err != nil {
		return err
	}

	// From here on the status is on its way: a failure aborts the response.
	copyHeaders(w.Header(), a.resp.Header, extra)
	w.WriteHeader(a.resp.StatusCode)
	out := &clientWriter{w: w, rc: http.NewResponseController(w), limit: c.stall()}
	defer out.clearDeadline()

	temp, err := c.Store.Stage(a.ctx, &tee{src: a.body, out: out}, o)
	switch {
	case err != nil && out.err != nil:
		err = fmt.Errorf("upstream: the client went away: %w", out.err)
	case err != nil:
		err = a.stageError(ctx, err)
	default:
		err = a.checkLength()
	}
	if err != nil {
		if temp != nil {
			temp.Discard()
		}
		c.abort(path, err)
	}
	defer temp.Discard()
	if err := out.finish(); err != nil {
		temp.Discard()
		c.abort(path, fmt.Errorf("upstream: the client went away: %w", err))
	}
	if commit == nil {
		return nil
	}
	if err := commit(&Fetched{Temp: temp, Header: a.resp.Header, Status: a.resp.StatusCode}); err != nil {
		c.log().Error("upstream: the relayed body was served but not stored", "path", logPath(path), "error", err)
		return fmt.Errorf("%w: %w", ErrServed, err)
	}
	return nil
}

// abort logs why a relay failed after its status was written, and ends the
// response without completing it.
func (c *Client) abort(path string, why error) {
	c.log().Warn("upstream: relay aborted, nothing stored", "path", logPath(path), "error", why)
	panic(http.ErrAbortHandler)
}

// WriteError answers an upstream failure for families that have no shape of
// their own for it. ErrNotFound and ErrOff are 404. A *StatusError with 401 or 403 is
// the same status. Anything else is 502. The body is {"message":"<text>"}
// as application/json; it never holds the Java body. WriteError returns the
// status it wrote.
func WriteError(w http.ResponseWriter, err error) int {
	status, text := http.StatusBadGateway, "The Java artifact service could not answer this request."
	var se *StatusError
	switch {
	case errors.Is(err, ErrNotFound), errors.Is(err, ErrOff):
		// Off: absent here is absent.
		status, text = http.StatusNotFound, "Not found."
	case errors.As(err, &se) && (se.Status == http.StatusUnauthorized || se.Status == http.StatusForbidden):
		status, text = se.Status, http.StatusText(se.Status)+"."
	case se != nil:
		text = fmt.Sprintf("The Java artifact service answered %d.", se.Status)
	case errors.Is(err, ErrUnreachable):
		text = "The Java artifact service did not answer."
	case errors.Is(err, ErrBroken):
		text = "The Java artifact service sent a broken body."
	}
	body, _ := json.Marshal(struct {
		Message string `json:"message"`
	}{text})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(body)
	return status
}

// --- one request to the Java service ---

// answer is one open answer of the Java service.
type answer struct {
	resp *http.Response
	// body is resp.Body under the stall rule. It counts the bytes read.
	body *stalledBody
	// ctx ends when the caller's ctx ends or when the body stalls.
	ctx    context.Context
	cancel context.CancelFunc
	watch  *stallWatch
}

// send makes one GET or HEAD. It returns after the answer's headers. The
// caller must close the answer.
func (c *Client) send(ctx context.Context, method string, who Caller, path string, accept []string) (*answer, error) {
	if !strings.HasPrefix(path, "/") {
		return nil, fmt.Errorf("upstream: path %q does not start with \"/\"", path)
	}
	ctx2, cancel := context.WithCancel(ctx)
	req, err := http.NewRequestWithContext(ctx2, method, c.Origin+path, nil)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("upstream: bad path %q: %w", logPath(path), err)
	}
	if who.Authorization != "" {
		req.Header.Set("Authorization", who.Authorization)
	}
	// identity: the stored bytes must be the real bytes.
	req.Header.Set("Accept-Encoding", "identity")
	if len(accept) > 0 {
		req.Header["Accept"] = append([]string(nil), accept...)
	} else {
		req.Header.Set("Accept", "*/*")
	}
	req.Header.Set("X-Qits-Caller", callerName)
	req.Header.Set("User-Agent", callerName)

	watch := &stallWatch{limit: c.stall(), cancel: cancel}
	watch.arm()
	resp, err := c.httpClient().Do(req)
	watch.disarm()
	if err != nil {
		cancel()
		if ctx.Err() != nil {
			return nil, fmt.Errorf("upstream: %w", ctx.Err())
		}
		return nil, fmt.Errorf("%w: %v", ErrUnreachable, err)
	}
	return &answer{
		resp:   resp,
		body:   &stalledBody{src: resp.Body, watch: watch},
		ctx:    ctx2,
		cancel: cancel,
		watch:  watch,
	}, nil
}

// close ends the request. A body that was not read to its end takes its
// connection with it.
func (a *answer) close() {
	a.cancel()
	a.resp.Body.Close()
}

func (a *answer) success() bool {
	return a.resp.StatusCode >= 200 && a.resp.StatusCode <= 299
}

// failure turns an answer that is not a success into its error. It reads at
// most 64 KiB of the body.
func (a *answer) failure() error {
	body, _ := io.ReadAll(io.LimitReader(a.body, maxErrorBody))
	if s := a.resp.StatusCode; s == http.StatusNotFound || s == http.StatusGone {
		return ErrNotFound
	}
	return &StatusError{Status: a.resp.StatusCode, Header: a.resp.Header, Body: body}
}

// checkGet refuses a GET answer before its body is read: any status but
// 200, and a Content-Length over the cap.
func (a *answer) checkGet(o blobfs.WriteOptions) error {
	if a.resp.StatusCode != http.StatusOK {
		return a.failure()
	}
	if o.MaxBytes > 0 && a.resp.ContentLength > o.MaxBytes {
		return fmt.Errorf("upstream: %w", &blobfs.TooLargeError{Limit: o.MaxBytes})
	}
	return nil
}

// checkLength compares the bytes read with the Content-Length, when the
// answer has one.
func (a *answer) checkLength() error {
	if want := a.resp.ContentLength; want >= 0 && a.body.n != want {
		return fmt.Errorf("%w: got %d bytes, Content-Length is %d", ErrBroken, a.body.n, want)
	}
	return nil
}

// stageError names why staging the body failed. parent is the caller's ctx.
func (a *answer) stageError(parent context.Context, err error) error {
	var tooLarge *blobfs.TooLargeError
	switch {
	case parent.Err() != nil:
		return fmt.Errorf("upstream: %w", parent.Err())
	case errors.As(err, &tooLarge):
		return fmt.Errorf("upstream: %w", err)
	case errors.Is(err, blobfs.ErrDigestMismatch), errors.Is(err, blobfs.ErrSizeMismatch):
		return fmt.Errorf("%w: %w", ErrBroken, err)
	case a.watch.fired.Load():
		return fmt.Errorf("%w: nothing arrived for %s", ErrBroken, a.watch.limit)
	case a.body.err != nil:
		return fmt.Errorf("%w: %v", ErrBroken, a.body.err)
	}
	// Not the Java service: the volume failed.
	return fmt.Errorf("upstream: %w", err)
}

// stallWatch cancels the request when one wait takes longer than limit.
// Only one goroutine arms and disarms it.
type stallWatch struct {
	limit  time.Duration
	cancel context.CancelFunc
	timer  *time.Timer
	fired  atomic.Bool
}

func (s *stallWatch) arm() {
	if s.timer == nil {
		s.timer = time.AfterFunc(s.limit, func() {
			s.fired.Store(true)
			s.cancel()
		})
		return
	}
	s.timer.Reset(s.limit)
}

func (s *stallWatch) disarm() { s.timer.Stop() }

// stalledBody reads the answer's body with the watch armed for each Read.
type stalledBody struct {
	src   io.Reader
	watch *stallWatch
	n     int64
	// err is the first read error that is not io.EOF.
	err error
}

func (b *stalledBody) Read(p []byte) (int, error) {
	b.watch.arm()
	n, err := b.src.Read(p)
	b.watch.disarm()
	b.n += int64(n)
	if err != nil && err != io.EOF && b.err == nil {
		b.err = err
	}
	return n, err
}

// --- the client side of Relay ---

// tee gives Stage the body and sends every chunk it read to the client.
type tee struct {
	src io.Reader
	out *clientWriter
}

func (t *tee) Read(p []byte) (int, error) {
	n, err := t.src.Read(p)
	if n > 0 {
		if werr := t.out.write(p[:n]); werr != nil {
			// The client went away: stop the copy.
			return 0, werr
		}
	}
	return n, err
}

// clientWriter writes the body to the client but keeps the last byte back.
// finish sends that byte once the staged file passed every check.
type clientWriter struct {
	w     http.ResponseWriter
	rc    *http.ResponseController
	limit time.Duration
	held  [1]byte
	has   bool
	// err is the first failed write.
	err error
}

func (o *clientWriter) write(p []byte) error {
	if o.err != nil {
		return o.err
	}
	o.deadline()
	if o.has {
		if _, err := o.w.Write(o.held[:]); err != nil {
			o.err = err
			return err
		}
	}
	last := len(p) - 1
	o.held[0], o.has = p[last], true
	if last > 0 {
		if _, err := o.w.Write(p[:last]); err != nil {
			o.err = err
			return err
		}
	}
	return o.flush()
}

func (o *clientWriter) finish() error {
	if o.err != nil || !o.has {
		return o.err
	}
	o.deadline()
	o.has = false
	if _, err := o.w.Write(o.held[:]); err != nil {
		o.err = err
		return err
	}
	return o.flush()
}

// deadline gives the next write limit time. A writer without deadlines is
// fine.
func (o *clientWriter) deadline() {
	_ = o.rc.SetWriteDeadline(time.Now().Add(o.limit))
}

// clearDeadline takes the deadline off again, so it does not hit the next
// response on the same connection.
func (o *clientWriter) clearDeadline() {
	_ = o.rc.SetWriteDeadline(time.Time{})
}

func (o *clientWriter) flush() error {
	if err := o.rc.Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
		o.err = err
		return err
	}
	return nil
}

func copyHeaders(dst, src http.Header, extra []string) {
	for _, names := range [][]string{relayHeaders, extra} {
		for _, name := range names {
			if v := src.Values(name); len(v) > 0 {
				dst[http.CanonicalHeaderKey(name)] = append([]string(nil), v...)
			}
		}
	}
	dst.Set(Header, headerValue)
}

// --- defaults ---

func (c *Client) log() *slog.Logger {
	if c.Log != nil {
		return c.Log
	}
	return slog.Default()
}

func (c *Client) stall() time.Duration {
	if c.StallTimeout > 0 {
		return c.StallTimeout
	}
	return defaultStall
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// defaultHTTP is shared by every Client without its own HTTP client, so
// they share one connection pool.
var defaultHTTP = sync.OnceValue(func() *http.Client {
	return &http.Client{
		CheckRedirect: noRedirect,
		Transport: &http.Transport{
			// No proxy: the Java service is on the platform's own network.
			DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
			// The transport must not ask for gzip and unpack it.
			DisableCompression:  true,
			ForceAttemptHTTP2:   true,
			MaxIdleConns:        64,
			MaxIdleConnsPerHost: 32,
			IdleConnTimeout:     90 * time.Second,
		},
	}
})

// httpClient is the client to send with. A client the caller set is copied
// so that it too never follows a redirect: a redirect could carry the
// credential to another host.
func (c *Client) httpClient() *http.Client {
	if c.HTTP == nil {
		return defaultHTTP()
	}
	hc := *c.HTTP
	hc.CheckRedirect = noRedirect
	return &hc
}

// logPath is path without its query: a query may hold a token.
func logPath(path string) string {
	if i := strings.IndexByte(path, '?'); i >= 0 {
		return path[:i]
	}
	return path
}
