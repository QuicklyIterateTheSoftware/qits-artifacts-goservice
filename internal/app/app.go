// Package app holds what every family shares: the volume, the database, the
// role checks and the publish guard. main builds one Deps; the
// tests build theirs with testkit.
//
// A family is one package under internal/ that exposes
//
//	func Family() app.Family
//
// and is listed once in internal/families. It registers its own routes, and
// nothing else knows its paths.
package app

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/config"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/ingress"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
)

// The roles the service knows.
const (
	RoleAdmin = "qits:admin"
	// RoleAdminAgent is an admin agent's, beside RoleAgent.
	RoleAdminAgent = "qits:admin-agent"
	RoleAgent      = "qits:agent"
	RoleSystem     = auth.RoleSystem
	RoleCIRun      = ingress.RoleCIRun
)

// ReadRoles may read the explorer API under /artifacts/api.
var ReadRoles = []string{RoleAdmin, RoleAgent, RoleSystem, RoleCIRun}

// DB is the service's database: queries and transactions. *db.Pool of
// qits-integrations-golib is one.
type DB interface {
	store.DBTX
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Mux is what a family registers its routes on. *http.ServeMux is one; so is
// the recorder of the OpenAPI check and of the route test.
type Mux interface {
	Handle(pattern string, handler http.Handler)
	HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request))
}

// Deps is everything a handler may use.
type Deps struct {
	Config config.Config
	// DB is the metadata database.
	DB DB
	// Volume is the file layer on /data: staged, hashed, atomic writes.
	Volume *blobfs.Store
	// Files joins Volume and the stored_file table: publish a file with its
	// row, open a file by its row, delete both.
	Files *files.Files
	// Auth checks bearers. Use Roles for a route that needs a role.
	Auth *auth.Validator
	// Guard is the publish guard. A wire family claims its surface on it.
	Guard *ingress.PublishGuard
	// Tokens gives this service's own bearer (qits:system), for calls to
	// other services (the GC's pin reads). Nil in most tests.
	Tokens TokenSource
	Log    *slog.Logger
	// Now is the clock; time.Now when nil.
	Now func() time.Time

	counters  map[string]Counter
	startWork []<-chan struct{}
	stops     []func(context.Context) error
}

// AtStop registers what ends a family's work that belongs to no request, such
// as fill.Filler.Shutdown. A family calls it in its Register.
func (d *Deps) AtStop(stop func(ctx context.Context) error) { d.stops = append(d.stops, stop) }

// Stop runs the AtStop functions, all at once, and returns when they are
// done. ctx bounds them. Call it after the HTTP server has drained.
func (d *Deps) Stop(ctx context.Context) error {
	errs := make([]error, len(d.stops))
	var wg sync.WaitGroup
	for i, stop := range d.stops {
		wg.Go(func() { errs[i] = stop(ctx) })
	}
	wg.Wait()
	return errors.Join(errs...)
}

// StartWork says that a family's Start has background work that belongs to
// the start, such as a repair of its rows. The family calls the returned
// function when that work is over. Start calls it on its own goroutine, before
// it starts the work's.
func (d *Deps) StartWork() (done func()) {
	over := make(chan struct{})
	d.startWork = append(d.startWork, over)
	return sync.OnceFunc(func() { close(over) })
}

// AwaitStartWork waits until all start work is over. The service itself
// serves without waiting; a test waits, so that the work does not change the
// rows the test then writes.
func (d *Deps) AwaitStartWork() {
	for _, over := range d.startWork {
		<-over
	}
}

// Counter gives one repository's figures in GET /artifacts/api/repositories:
// what the Java service counts as items for that repository type, and the
// bytes of the distinct files it holds.
type Counter func(ctx context.Context, repository string) (items, sizeBytes int64, err error)

// CountWith sets the counter for a repository type (its stored key, for
// example "NPM_PACKAGES"). A family calls it in its Register. Without one,
// the list counts the repository's stored_file rows and sums their sizes.
func (d *Deps) CountWith(typeKey string, c Counter) {
	if d.counters == nil {
		d.counters = map[string]Counter{}
	}
	d.counters[typeKey] = c
}

// CounterOf returns the counter of a repository type, or nil.
func (d *Deps) CounterOf(typeKey string) Counter { return d.counters[typeKey] }

// TokenSource gives the service's own bearer.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

// Queries returns the sqlc queries on the database.
func (d *Deps) Queries() *store.Queries { return store.New(d.DB) }

// Clock is the current time.
func (d *Deps) Clock() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

// Roles wraps a route so that only a valid bearer with one of roles reaches
// it: 401 without a valid bearer, 403 with the wrong roles, 503 when the idp
// is out of reach. With no roles any valid bearer passes. qits:system passes
// every check (owner ruling qits-3092).
func (d *Deps) Roles(roles ...string) func(http.Handler) http.Handler {
	return d.Auth.Middleware(roles...)
}

// Read wraps a route of the explorer API that the four read roles may call.
func (d *Deps) Read(h http.Handler) http.Handler { return d.Roles(ReadRoles...)(h) }

// Fail logs why r failed and answers 500 with no detail.
func (d *Deps) Fail(w http.ResponseWriter, r *http.Request, what string, err error) {
	d.LogFailure(r, what+" failed", err)
	w.WriteHeader(http.StatusInternalServerError)
}

// Failure is why an operation of the generated API answers 500.
type Failure struct {
	What string
	Err  error
}

func (f *Failure) Error() string { return f.What + " failed: " + f.Err.Error() }
func (f *Failure) Unwrap() error { return f.Err }

// ErrLogged is an error that is in the log already.
var ErrLogged = errors.New("app: logged already")

// Failed is Fail for the generated API (apicall.Failure): it logs err, and the 500 has no body.
func (d *Deps) Failed(r *http.Request, err error) any {
	if errors.Is(err, ErrLogged) {
		return nil
	}
	f := &Failure{What: "the request", Err: err}
	errors.As(err, &f)
	d.LogFailure(r, f.What+" failed", f.Err)
	return nil
}

// LogFailure logs err, why r failed: at debug when r's own caller went away
// and err is that cancellation, else at error. A call beneath that was
// cancelled or timed out while the caller waits is an error (qits-4800).
func (d *Deps) LogFailure(r *http.Request, msg string, err error, args ...any) {
	level := slog.LevelError
	if httpx.CallerGone(r, err) {
		level = slog.LevelDebug
	}
	d.Log.Log(r.Context(), level, msg, append(args, "error", err)...)
}

// Family is one protocol family's part of the service.
type Family struct {
	// Name is the package name under internal/.
	Name string
	// Register registers the family's routes on mux, and claims its publish
	// surface on d.Guard when it has one.
	Register func(mux Mux, d *Deps)
	// Hidden are the route patterns the Java service leaves out of its API
	// document (docs/openapi.yml), so the document check skips them.
	Hidden []string
	// Listeners are the family's durable event listeners, if any. They run
	// on the service's event bus (main wires it).
	Listeners func(d *Deps) []eventstream.Listener
	// Start runs the family's background work until ctx ends, if any. It is
	// called once, after the migrations and before the server listens. Two
	// processes run it during a deploy: take a lock (Lock) for work that
	// must run once at a time.
	Start func(ctx context.Context, d *Deps) error
}

// Documented is mux without the hidden routes: what the OpenAPI document
// holds. Hide a route the Java service leaves out of its own document.
func Documented(mux Mux, hidden ...string) Mux {
	set := map[string]bool{}
	for _, p := range hidden {
		set[p] = true
	}
	return documented{mux, set}
}

type documented struct {
	Mux
	hidden map[string]bool
}

func (d documented) Handle(pattern string, h http.Handler) {
	if !d.hidden[pattern] {
		d.Mux.Handle(pattern, h)
	}
}

func (d documented) HandleFunc(pattern string, h func(http.ResponseWriter, *http.Request)) {
	if !d.hidden[pattern] {
		d.Mux.HandleFunc(pattern, h)
	}
}
