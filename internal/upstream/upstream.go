// Package upstream reads from the Java artifact service that this Go
// service replaces. It exists only for the migration (copy-on-read): when a
// read misses locally, the family asks the Java service for the same path,
// serves the answer and stores it.
//
// The credential rule (owner ruling: a call between services carries the
// calling service's own bearer):
//
//   - Every request carries this service's own qits:system bearer. The
//     caller's credential never goes upstream.
//   - That bearer passes every role check of the Java service. So this
//     package applies the Java rule itself, before it sends: a read under
//     /artifacts/api/ needs a caller with qits:admin, qits:agent,
//     qits:system or qits:ci-run (or the service's own work, Service()).
//     Without one the answer is a 403 that never left this process.
//   - The garbage collection and the purge are never asked upstream, also
//     not as a read.
//   - The bearer goes to the one configured origin only, and no redirect is
//     followed. Plain http is allowed for a wire alias on the private
//     overlay (a host name with no dot) and for loopback; any other origin
//     must be https on a platform host (qits.<domain>).
//
// Writes never go upstream: the package sends only GET and HEAD, without a
// body. To remove the migration, delete this package and its call sites.
package upstream

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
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
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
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

	// ErrNoCredential: the client has no bearer of its own, or the idp did
	// not give one. Nothing was sent: no request goes upstream without it.
	ErrNoCredential = errors.New("upstream: this service has no bearer of its own for the Java service")
	// ErrNeverForwarded: the path is one this service never asks the Java
	// service for (the garbage collection, the purge). Nothing was sent.
	ErrNeverForwarded = errors.New("upstream: this path is never asked of the Java service")

	errNoStore = errors.New("upstream: the client has no store to stage bodies in")
)

// StatusError: the Java service answered with a status that is neither
// success nor a miss (401, 403, 5xx, a 3xx). Body holds at most 64 KiB of
// the answer's body.
type StatusError struct {
	Status int
	Header http.Header
	Body   []byte
	// local: this process refused before sending (the caller lacks a role).
	local bool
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
	// Tokens gives this service's own bearer. Every request carries it.
	// Without it nothing is sent (ErrNoCredential).
	Tokens TokenSource

	// skipUntil is when listing calls ask the Java service again, as Unix
	// nanoseconds (see Listing).
	skipUntil atomic.Int64
}

// TokenSource gives this service's own bearer (qits:system).
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

// Options are what New needs.
type Options struct {
	// Origin is scheme://host[:port] of the Java service. "" is off.
	Origin string
	// Domain is the platform domain: an https origin must be a host of
	// qits.<domain>.
	Domain string
	// Tokens gives this service's own bearer. Required with an origin.
	Tokens TokenSource
	// Store is where bodies are staged.
	Store *blobfs.Store
	Log   *slog.Logger
}

// New checks the origin and returns a Client. The origin must have a host
// and no path, query, fragment or user info. An origin of "" returns
// (nil, nil): off.
//
// Where the bearer may go: plain http only to a host name with no dot (a
// wire alias on the private overlay, which no name outside resolves) or to
// loopback; https only to a platform host (httpx.BearerAllowed). The bearer
// is this service's qits:system credential, so any other origin is refused
// here, at the start, and not at the first read.
func New(o Options) (*Client, error) {
	origin := o.Origin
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
	case !bearerMayGoTo(u, o.Domain):
		return nil, fmt.Errorf("upstream: origin %q: this service's bearer goes only to http://<alias with no dot>[:port], to loopback, or to https://<host>.qits.%s", origin, o.Domain)
	case o.Tokens == nil:
		return nil, fmt.Errorf("upstream: origin %q: no bearer of this service's own to send", origin)
	}
	return &Client{Origin: origin, Store: o.Store, Log: o.Log, Tokens: o.Tokens}, nil
}

// bearerMayGoTo is the rule of New.
func bearerMayGoTo(u *url.URL, domain string) bool {
	host := u.Hostname()
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	if u.Scheme == "http" {
		return !strings.Contains(host, ".") || host == "localhost"
	}
	return domain != "" && httpx.BearerAllowed(u, domain, nil)
}

// Enabled reports whether a Java origin is configured. A nil Client is off.
func (c *Client) Enabled() bool { return c != nil && c.Origin != "" }

// Caller is who asked for the read. Its credential never goes upstream; its
// roles decide whether a role-guarded read may be asked at all.
type Caller struct {
	roles   []string
	service bool
}

// Service is this service's own work (the backfill): no caller stands
// behind the read.
func Service() Caller { return Caller{service: true} }

// CallerOf is the caller of the request being served, as the gate checked
// it. A request with no checked claims (a browser session) has no roles.
func CallerOf(r *http.Request) Caller {
	if claims := auth.ClaimsFrom(r.Context()); claims != nil {
		return Caller{roles: claims.Groups}
	}
	return Caller{}
}

// apiPrefix is where the Java service checks a role on a read. Every other
// read path needs only a valid credential.
const apiPrefix = "/artifacts/api/"

// readRoles are the roles the Java service admits to a read under apiPrefix.
var readRoles = []string{"qits:admin", "qits:agent", auth.RoleSystem, "qits:ci-run"}

// mayRead applies the Java service's role rule to path. This service sends
// its own qits:system bearer, which would pass every check there.
func (who Caller) mayRead(path string) bool {
	if who.service || !strings.HasPrefix(path, apiPrefix) {
		return true
	}
	for _, have := range who.roles {
		for _, want := range readRoles {
			if have == want {
				return true
			}
		}
	}
	return false
}

// neverForwarded: the garbage collection and the purge of the Java service.
// A sweep or a purge there would delete what this service still copies from.
func neverForwarded(path string) bool {
	path = logPath(path)
	return strings.HasPrefix(path, apiPrefix+"gc/") || path == apiPrefix+"gc" ||
		(strings.HasPrefix(path, apiPrefix+"applications/") && strings.HasSuffix(path, "/purge"))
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
func (c *Client) Exists(ctx context.Context, who Caller, path string) (_ bool, _ http.Header, err error) {
	if !c.Enabled() {
		return false, nil, nil
	}
	defer func() { c.note(ctx, err) }()
	a, err := c.send(ctx, http.MethodHead, who, path, nil, nil)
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
// bytes or the digest, and for the backfill (Service()). The caller must Commit or Discard Fetched.Temp.
//
// o is passed to blobfs.Stage (MaxBytes, Hashes, SHA256, ...). When the
// answer has a Content-Length, it must equal the bytes read, else the error
// is ErrBroken. A *blobfs.TooLargeError and blobfs.ErrDigestMismatch come
// back wrapped, so errors.As and errors.Is work; a digest or size mismatch
// is also ErrBroken. Only a 200 is success. Off: ErrOff. On any error
// nothing is left on the volume.
func (c *Client) Fetch(ctx context.Context, who Caller, path string, o blobfs.WriteOptions) (_ *Fetched, err error) {
	if !c.Enabled() {
		return nil, ErrOff
	}
	if c.Store == nil {
		return nil, errNoStore
	}
	defer func() { c.note(ctx, err) }()
	a, err := c.send(ctx, http.MethodGet, who, path, nil, nil)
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
func (c *Client) GetJSON(ctx context.Context, who Caller, path string, maxBytes int64, v any) (err error) {
	if !c.Enabled() {
		return ErrOff
	}
	if maxBytes <= 0 {
		maxBytes = defaultJSONBytes
	}
	defer func() { c.note(ctx, err) }()
	a, err := c.send(ctx, http.MethodGet, who, path, []string{"application/json"}, nil)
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

// PostJSON POSTs body as JSON to path and decodes a 200 answer into v, as
// GetJSON does. Only this service's own work may call it (Service): a
// caller's request never writes to the Java service. It is for the
// migration's calls that change the old store (qits-3560).
func (c *Client) PostJSON(ctx context.Context, who Caller, path string, body any, maxBytes int64, v any) (err error) {
	if !c.Enabled() {
		return ErrOff
	}
	if !who.service {
		return &StatusError{Status: http.StatusForbidden, Header: http.Header{}, local: true}
	}
	if maxBytes <= 0 {
		maxBytes = defaultJSONBytes
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("upstream: the request body: %w", err)
	}
	a, err := c.send(ctx, http.MethodPost, who, path, []string{"application/json"}, raw)
	if err != nil {
		return err
	}
	defer a.close()
	if err := a.checkGet(blobfs.WriteOptions{MaxBytes: maxBytes}); err != nil {
		return err
	}
	got, err := io.ReadAll(io.LimitReader(a.body, maxBytes+1))
	switch {
	case err != nil && ctx.Err() != nil:
		return fmt.Errorf("upstream: %w", ctx.Err())
	case err != nil && a.watch.fired.Load():
		return fmt.Errorf("%w: nothing arrived for %s", ErrBroken, a.watch.limit)
	case err != nil:
		return fmt.Errorf("%w: %v", ErrBroken, err)
	case int64(len(got)) > maxBytes:
		return fmt.Errorf("upstream: %w", &blobfs.TooLargeError{Limit: maxBytes})
	}
	if err := a.checkLength(); err != nil {
		return err
	}
	if err := json.Unmarshal(got, v); err != nil {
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
// client gets the first bytes at once (a large image layer). The Accept
// header comes from r; no other header of r goes upstream, so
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
// When the volume cannot take the copy (full, read-only), the client still
// gets the whole body, under the same checks; nothing is stored, the error
// is logged, and Relay returns ErrServed.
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
	a, err := c.send(ctx, r.Method, CallerOf(r), path, r.Header.Values("Accept"), nil)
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

	// When the digest is known, hash what the client gets too: if the
	// volume fails, the rest still goes to the client and must be checked.
	src := &digester{src: a.body}
	if o.SHA256 != "" {
		src.hash = sha256.New()
	}
	temp, err := c.Store.Stage(a.ctx, &tee{src: src, out: out}, o)
	switch {
	case err != nil && out.err != nil:
		err = fmt.Errorf("upstream: the client went away: %w", out.err)
	case err != nil && a.volumeFailed(ctx, err):
		// The volume cannot take the copy (full, read-only): the client
		// still gets every byte; only the store is lost.
		c.log().Error("upstream: the copy could not be stored; the client gets the body anyway", "path", logPath(path), "error", err)
		if rest := a.sendRest(src, out, o); rest != nil {
			c.abort(path, rest)
		}
		if ferr := out.finish(); ferr != nil {
			c.abort(path, fmt.Errorf("upstream: the client went away: %w", ferr))
		}
		return fmt.Errorf("%w: %w", ErrServed, err)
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

// --- short calls and the pause after a failure ---

// ShortTimeout bounds a call made under Listing or Bounded: the whole call,
// answer and body. A listing must not wait the transport's 30 s for a
// Java service that hangs.
const ShortTimeout = 4 * time.Second

// Pause is how long listing calls skip the Java service after one failed.
// So a Java service that is down or hangs costs one ShortTimeout per Pause,
// not one per request.
const Pause = 30 * time.Second

// errSkipped: a listing call was not sent, because one failed less than
// Pause ago. It comes wrapped in ErrUnreachable.
var errSkipped = errors.New("not asked: a call failed less than " + Pause.String() + " ago")

type modeKey struct{}

type callMode int

const (
	_ callMode = iota
	listing
	bounded
)

// Listing marks ctx for a call whose answer is merged into what this store
// holds (a version list, a tag list, maven-metadata.xml). Such a call ends
// after ShortTimeout. After a failure, listing calls are not
// sent for Pause and fail at once with ErrUnreachable; only a failure of
// the Java service as a whole starts the pause (no answer, a 5xx), never a
// 4xx. The caller answers from this store alone when it holds something,
// marks the answer with MarkLocalOnly, and logs a warning.
func Listing(ctx context.Context) context.Context {
	return context.WithValue(ctx, modeKey{}, listing)
}

// Bounded marks ctx for a call that ends after ShortTimeout but is always
// sent: a presence check that a publish must not do without.
func Bounded(ctx context.Context) context.Context {
	return context.WithValue(ctx, modeKey{}, bounded)
}

// Outage reports whether err says that the Java service could not give an
// answer: it did not answer in time, refused this service's bearer,
// answered another error status or a broken body, or a listing call was
// skipped (all wrapped in ErrUnreachable, ErrBroken or a *StatusError).
// Not an outage: nil, ErrNotFound, ErrOff, a refusal of this process for
// the caller's roles, a caller that went away, and any error that did not
// come from this package.
func Outage(err error) bool {
	var se *StatusError
	switch {
	case err == nil, errors.Is(err, context.Canceled):
		return false
	case errors.As(err, &se):
		return !se.local
	}
	return errors.Is(err, ErrUnreachable) || errors.Is(err, ErrBroken) || errors.Is(err, ErrNoCredential) ||
		errors.Is(err, context.DeadlineExceeded)
}

// localOnly is the value of Header on an answer that lists this store
// alone because the Java service failed.
const localOnly = "unavailable"

// MarkLocalOnly marks an answer that lists this store alone because the
// Java service failed (see Listing): "X-Qits-Upstream: unavailable" and
// "Cache-Control: no-store", so no client keeps the partial list. Call it
// before the status is written, and after any other Cache-Control.
func MarkLocalOnly(w http.ResponseWriter) {
	w.Header().Set(Header, localOnly)
	w.Header().Set("Cache-Control", "no-store")
}

// KeepTimeout bounds the store of a copy after its client has its bytes.
const KeepTimeout = 2 * time.Minute

// Keeping is the context to store a relayed copy in (the commit of Relay):
// it outlives the client, who may hang up once it has its bytes, and ends
// after KeepTimeout.
func Keeping(r *http.Request) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(r.Context()), KeepTimeout)
}

// Resume ends a pause at once: the next listing call is sent.
func (c *Client) Resume() {
	if c != nil {
		c.skipUntil.Store(0)
	}
}

func (c *Client) skipping() bool {
	return time.Now().UnixNano() < c.skipUntil.Load()
}

// pauses reports whether err is a failure of the Java service as a whole,
// whatever the path: no answer (dial, reset, timeout), no bearer of this
// service's own, or a 5xx. A 4xx or a body that does not parse may depend
// on the path a caller chose, so it never starts the pause: else one caller
// could switch every other caller to lists of this store alone.
func pauses(err error) bool {
	var se *StatusError
	if errors.As(err, &se) {
		return !se.local && se.Status >= 500
	}
	return errors.Is(err, ErrUnreachable) || errors.Is(err, ErrNoCredential) || errors.Is(err, context.DeadlineExceeded)
}

// note starts the pause after a listing call failed in a way that pauses,
// and ends it after a listing call that got an answer.
func (c *Client) note(ctx context.Context, err error) {
	if mode, _ := ctx.Value(modeKey{}).(callMode); mode != listing || errors.Is(err, errSkipped) {
		return
	}
	switch {
	case pauses(err):
		if !c.skipping() {
			c.log().Warn("upstream: the Java service failed a listing call; listings skip it for a while", "pause", Pause, "error", err)
		}
		c.skipUntil.Store(time.Now().Add(Pause).UnixNano())
	case err == nil || errors.Is(err, ErrNotFound):
		c.skipUntil.Store(0)
	}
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

// send makes one request. body is a JSON request body; nil sends none. It
// returns after the answer's headers. The caller must close the answer.
func (c *Client) send(ctx context.Context, method string, who Caller, path string, accept []string, body []byte) (*answer, error) {
	if !strings.HasPrefix(path, "/") {
		return nil, fmt.Errorf("upstream: path %q does not start with \"/\"", path)
	}
	if neverForwarded(path) {
		return nil, fmt.Errorf("%w: %s", ErrNeverForwarded, logPath(path))
	}
	if !who.mayRead(path) {
		// What the Java service would have answered to the caller's own token.
		return nil, &StatusError{Status: http.StatusForbidden, Header: http.Header{}, local: true}
	}
	mode, _ := ctx.Value(modeKey{}).(callMode)
	if mode == listing && c.skipping() {
		return nil, fmt.Errorf("%w: %w", ErrUnreachable, errSkipped)
	}
	if c.Tokens == nil {
		return nil, ErrNoCredential
	}
	token, err := c.Tokens.Token(ctx)
	if err != nil || token == "" {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("upstream: %w", ctx.Err())
		}
		return nil, fmt.Errorf("%w: %v", ErrNoCredential, err)
	}
	var ctx2 context.Context
	var cancel context.CancelFunc
	if mode != 0 {
		ctx2, cancel = context.WithTimeout(ctx, ShortTimeout)
	} else {
		ctx2, cancel = context.WithCancel(ctx)
	}
	var reqBody io.Reader
	if body != nil {
		reqBody = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx2, method, c.Origin+path, reqBody)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("upstream: bad path %q: %w", logPath(path), err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	// The bearer goes to the configured origin and nowhere else.
	if origin, perr := url.Parse(c.Origin); perr != nil || req.URL.Scheme != origin.Scheme || req.URL.Host != origin.Host {
		cancel()
		return nil, fmt.Errorf("upstream: bad path %q: it leaves the Java origin", logPath(path))
	}
	req.Header.Set("Authorization", "Bearer "+token)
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

// volumeFailed reports whether a failed Stage failed on the volume, not
// on the Java body, the caller, the cap or a digest. parent is the
// caller's ctx.
func (a *answer) volumeFailed(parent context.Context, err error) bool {
	var tooLarge *blobfs.TooLargeError
	return parent.Err() == nil && a.ctx.Err() == nil && !errors.As(err, &tooLarge) &&
		!errors.Is(err, blobfs.ErrDigestMismatch) && !errors.Is(err, blobfs.ErrSizeMismatch) &&
		!a.watch.fired.Load() && a.body.err == nil
}

// sendRest sends the rest of the body to the client after the store
// failed, with the checks Stage would have made: the cap, the
// Content-Length and the digest. The last byte stays held back.
func (a *answer) sendRest(src *digester, out *clientWriter, o blobfs.WriteOptions) error {
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			if o.MaxBytes > 0 && a.body.n > o.MaxBytes {
				return fmt.Errorf("upstream: %w", &blobfs.TooLargeError{Limit: o.MaxBytes})
			}
			if werr := out.write(buf[:n]); werr != nil {
				return fmt.Errorf("upstream: the client went away: %w", werr)
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			if a.watch.fired.Load() {
				return fmt.Errorf("%w: nothing arrived for %s", ErrBroken, a.watch.limit)
			}
			return fmt.Errorf("%w: %v", ErrBroken, err)
		}
	}
	if err := a.checkLength(); err != nil {
		return err
	}
	if src.hash != nil && hex.EncodeToString(src.hash.Sum(nil)) != o.SHA256 {
		return fmt.Errorf("%w: the body does not match its digest", ErrBroken)
	}
	return nil
}

// digester passes the body on and hashes it when hash is set.
type digester struct {
	src  io.Reader
	hash hash.Hash
}

func (d *digester) Read(p []byte) (int, error) {
	n, err := d.src.Read(p)
	if d.hash != nil && n > 0 {
		d.hash.Write(p[:n])
	}
	return n, err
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
// service's bearer to another host.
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
