package contracts_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/config"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/contracts/states"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/families"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
	"qits.wohlben.eu/qits-integrations-golib/contracts"
)

// The provider: the whole service, every family, behind the real gate and
// publish guard. Every provider state gets a fresh
// one (fresh database, fresh volume), so no state cleans up after another.
// One front server stays at one address and serves whichever is current, so
// the pact verifier talks to one URL.
//
// The verifier times each state's set-up, and only the seeding is the state:
// starting a service (schema, migrations, idp key, every family's Start) and
// stopping the last one are not. So the front keeps one spare service, built
// in the background while the current state is checked: a set-up takes the
// spare (waiting for it when its build is still running), starts the next
// spare and seeds the one it took. The left state's service stops in the
// background too. The test's cleanup waits for both, and stops the spare
// nobody took.

// front is the provider's address.
type front struct {
	url     string
	current atomic.Pointer[backend]

	// t is the test the front was made for: every service is built on it,
	// whichever test or sub-test sets up the state, since a spare outlives
	// the sub-test whose set-up started it.
	t testing.TB
	// base is the directory the services' volumes and temp dirs go in: the
	// test's, taken on the test goroutine, so a background build never asks
	// the test for one.
	base string

	mu sync.Mutex
	// live is the backend set up last, stopped when the next state is set up.
	live *backend
	// spare is the backend being built for the next state, or nil.
	spare chan built
	// bg counts the background builds and stops.
	bg sync.WaitGroup
	// setupErr is why the current state could not be set up, or nil.
	setupErr error
	// last is the last answer the current backend gave through the front.
	last *seen
}

// backend is one provider state's service.
type backend struct {
	env    *testkit.Env
	tokens sync.Map // role(s) → bearer
	t      testing.TB
	// scope holds the service's cleanups; closing it stops the service.
	scope *scope
	// clock is the service's clock, which the state may set; ctx ends when
	// the service stops.
	clock *states.Clock
	ctx   context.Context
}

// built is a background build's outcome.
type built struct {
	b   *backend
	err error
}

// seen is one answer, as the status report needs it.
type seen struct {
	method, path string
	status       int
	header       http.Header
}

func newFront(t *testing.T) *front {
	t.Helper()
	// Before the cleanups below: the directory goes after them.
	p := &front{t: t, base: t.TempDir()}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := p.current.Load()
		if b == nil {
			http.Error(w, "no provider state is set up", http.StatusInternalServerError)
			return
		}
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		b.env.Handler.ServeHTTP(rec, r)
		p.mu.Lock()
		p.last = &seen{method: r.Method, path: r.URL.EscapedPath(), status: rec.status, header: w.Header().Clone()}
		p.mu.Unlock()
	}))
	t.Cleanup(srv.Close)
	// Before the server closes and before the test's Postgres stops: nothing
	// built here outlives the test.
	t.Cleanup(func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.spare != nil {
			if r := <-p.spare; r.b != nil {
				r.b.scope.close()
			}
			p.spare = nil
		}
		if p.live != nil {
			p.live.scope.close()
			p.live = nil
		}
		p.bg.Wait()
	})
	p.url = srv.URL
	return p
}

type statusRecorder struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (s *statusRecorder) WriteHeader(code int) {
	if !s.wrote {
		s.status, s.wrote = code, true
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(p []byte) (int, error) {
	s.wrote = true
	return s.ResponseWriter.Write(p)
}

// Unwrap lets http.ResponseController reach the real writer (deadlines, flush).
func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// setUp serves a fresh service, makes state on it and returns the state's
// params. The service is the spare when there is one (built in the
// background), else one built now; either way the next spare starts building
// before the state is seeded. With an error the service is still served, so
// the request that follows shows what the service answers without the state;
// a service that could not start is none, and the front answers 500.
//
// A spare whose build failed is built once more here, on the caller's time:
// a build fails only when the service cannot start (no database, a migration
// or a family's Start failing), and the second error is then the state's.
func (p *front) setUp(state string) (map[string]string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.last, p.setupErr = nil, nil
	var r built
	if p.spare != nil {
		r = <-p.spare
		p.spare = nil
	}
	if r.b == nil {
		r.b, r.err = p.build()
	}
	if old := p.live; old != nil {
		p.bg.Add(1)
		go func() {
			defer p.bg.Done()
			old.scope.close()
		}()
	}
	p.live = r.b
	p.current.Store(r.b)
	p.startSpare()
	if r.err != nil {
		p.setupErr = r.err
		return nil, r.err
	}
	b := r.b
	params, err := states.SetUp(&states.Context{Ctx: b.ctx, URL: b.env.URL, Deps: b.env.Deps, Token: b.token, Clock: b.clock}, state)
	p.setupErr = err
	return params, err
}

// startSpare builds the next state's service in the background.
func (p *front) startSpare() {
	ch := make(chan built, 1)
	p.spare = ch
	p.bg.Add(1)
	go func() {
		defer p.bg.Done()
		b, err := p.build()
		ch <- built{b: b, err: err}
	}()
}

// build starts a service on a scope of its own. A failure the service's
// start reports on the scope (testkit calls Fatal and Error on it) is the
// error; the scope's cleanups have then run, and the test is never failed:
// the build may run on a goroutine of its own.
func (p *front) build() (b *backend, err error) {
	sc := &scope{TB: p.t, base: p.base}
	defer func() {
		if v := recover(); v != nil {
			if _, ok := v.(scopeAbort); !ok {
				panic(v)
			}
		}
		if err = sc.failure(); err != nil {
			sc.close()
			b = nil
		}
	}()
	ctx, cancel := context.WithCancel(context.Background())
	sc.Cleanup(cancel)
	clock := &states.Clock{}
	opts := testkit.Options{Families: families.All(), Now: clock.Now,
		// The recordings were made on the domain localhost (the Go module
		// prefix qits.localhost is in the params).
		Config: func(c *config.Config) { c.Domain = "localhost" }}
	env := testkit.Start(sc, opts)
	// Cancel again before the services stop: cleanups run last first, and
	// a set-up may hold a connection until ctx ends.
	sc.Cleanup(cancel)
	return &backend{t: sc, env: env, scope: sc, clock: clock, ctx: ctx}, nil
}

// forget drops the last answer and set-up error, before the next interaction.
func (p *front) forget() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.last, p.setupErr = nil, nil
}

// seenLast returns the last answer and the current state's set-up error.
func (p *front) seenLast() (*seen, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.last, p.setupErr
}

// token is a bearer of the current service's idp with the roles given
// ("qits:admin", or several joined by "+").
func (b *backend) token(roles string) string {
	if v, ok := b.tokens.Load(roles); ok {
		return v.(string)
	}
	tok := b.env.Idp.Mint(b.t, strings.Split(roles, "+"), map[string]any{"sub": "contract-" + strings.ReplaceAll(roles, ":", "-")})
	b.tokens.Store(roles, tok)
	return tok
}

// The callers of the contract checks. No pact and no recording carries an
// Authorization header, so the check adds one, by the Java suite's rule
// (ConsumerPactVerificationTest, GoldenMasterRecordingTest). The Java suite
// ran without the gate, so its wire calls had no caller; here every request
// needs one.
const (
	callerCIRun    = app.RoleCIRun
	callerSystem   = app.RoleSystem
	callerOperator = app.RoleAdmin
	// A consumer service calls as qits:system; a person's tool as qits:admin.
	// One bearer with both stands for every consumer of the pacts.
	callerConsumer = app.RoleAdmin + "+" + app.RoleSystem
)

// wirePrefixes are the publish surfaces the guard claims: only a CI run
// writes there.
var wirePrefixes = []string{"/artifacts/maven/", "/artifacts/npm/", "/artifacts/go/", "/artifacts/docs/",
	"/artifacts/sboms/", "/artifacts/daemons/", "/v2/"}

// callerOf is the role that sends method and path; reader is who reads.
func callerOf(method, path, reader string) string {
	write := method != http.MethodGet && method != http.MethodHead
	switch {
	case strings.HasSuffix(path, "/sweep") || strings.HasSuffix(path, "/purge"):
		return callerSystem
	case write && strings.HasPrefix(path, "/artifacts/api/repositories/") && strings.HasSuffix(path, "/blobs"):
		return callerCIRun
	case write:
		for _, prefix := range wirePrefixes {
			if strings.HasPrefix(path, prefix) {
				return callerCIRun
			}
		}
	}
	return reader
}

// authorize sets the caller's bearer on a request to the current service.
func (p *front) authorize(r *http.Request, reader string) {
	b := p.current.Load()
	if b == nil {
		return
	}
	r.Header.Set("Authorization", "Bearer "+b.token(callerOf(r.Method, r.URL.Path, reader)))
}

// scope is a test's TB whose cleanups run when the state it was made for is
// left, not when the test ends: a check sets up a state per interaction, and
// a service each. It is built on any goroutine, so it never reports to the
// test: a failure is recorded (failure returns it), and Fatal and FailNow
// abort the build with a scopeAbort panic, which build recovers. Its temp
// dirs go under base, not to the test.
type scope struct {
	testing.TB
	base     string
	mu       sync.Mutex
	cleanups []func()
	failed   bool
	errs     []string
}

// scopeAbort is the panic of a scope's FailNow.
type scopeAbort struct{}

func (s *scope) Helper() {}

func (s *scope) record(msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failed = true
	if msg != "" {
		s.errs = append(s.errs, msg)
	}
}

func (s *scope) Fail()                             { s.record("") }
func (s *scope) FailNow()                          { s.record(""); panic(scopeAbort{}) }
func (s *scope) Error(args ...any)                 { s.record(fmt.Sprint(args...)) }
func (s *scope) Errorf(format string, args ...any) { s.record(fmt.Sprintf(format, args...)) }
func (s *scope) Fatal(args ...any)                 { s.Error(args...); s.FailNow() }
func (s *scope) Fatalf(format string, args ...any) { s.Errorf(format, args...); s.FailNow() }
func (s *scope) SkipNow()                          { s.record("skipped"); panic(scopeAbort{}) }
func (s *scope) Skip(args ...any)                  { s.Error(args...); s.SkipNow() }
func (s *scope) Skipf(format string, args ...any)  { s.Errorf(format, args...); s.SkipNow() }

func (s *scope) Failed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.failed
}

// failure is what failed the scope, or nil.
func (s *scope) failure() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.failed {
		return nil
	}
	if len(s.errs) == 0 {
		return errors.New("starting the service failed")
	}
	return errors.New("starting the service: " + strings.Join(s.errs, "; "))
}

func (s *scope) Cleanup(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cleanups = append(s.cleanups, f)
}

func (s *scope) TempDir() string {
	dir, err := os.MkdirTemp(s.base, "state")
	if err != nil {
		s.Fatal(err)
	}
	s.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func (s *scope) close() {
	s.mu.Lock()
	fs := s.cleanups
	s.cleanups = nil
	s.mu.Unlock()
	for i := len(fs) - 1; i >= 0; i-- {
		fs[i]()
	}
}

// The golden-master index (golden-masters/index.json), as the Java recorder
// (GoldenMasterRecordingTest) writes it.
type goldenIndex struct {
	FormatVersion int           `json:"formatVersion"`
	Provider      string        `json:"provider"`
	States        []goldenState `json:"states"`
}

type goldenState struct {
	Name       string            `json:"name"`
	Slug       string            `json:"slug"`
	Params     map[string]string `json:"params"`
	Operations []goldenOp        `json:"operations"`
}

type goldenOp struct {
	OperationID     string            `json:"operationId"`
	Method          string            `json:"method"`
	Path            string            `json:"path"`
	Query           map[string]string `json:"query"`
	ContentType     string            `json:"contentType"`
	Body            json.RawMessage   `json:"body"`
	BodyBase64      *string           `json:"bodyBase64"`
	Headers         map[string]string `json:"headers"`
	Status          int               `json:"status"`
	File            *string           `json:"file"`
	ResponseHeaders map[string]string `json:"responseHeaders"`
	Frozen          struct {
		Volatile       []string `json:"volatile"`
		ListFilteredTo *string  `json:"listFilteredTo"`
		AlsoFilteredTo []string `json:"alsoFilteredTo"`
	} `json:"frozen"`
}

// goldenDir is the golden-masters directory .config/qits/release.yml names.
func goldenDir(t testing.TB) string {
	t.Helper()
	root := contracts.RepositoryRoot(".")
	decl, err := contracts.ReadDeclaration(root)
	if err != nil {
		t.Fatal(err)
	}
	if decl.GoldenMasters == "" {
		t.Fatal(".config/qits/release.yml declares no contracts.golden-masters")
	}
	return filepath.Join(root, decl.GoldenMasters)
}

func readGoldenIndex(t testing.TB) goldenIndex {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(goldenDir(t), "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	var index goldenIndex
	if err := json.Unmarshal(raw, &index); err != nil {
		t.Fatal(err)
	}
	if len(index.States) == 0 {
		t.Fatal("golden-masters/index.json records no state")
	}
	return index
}

// setupReason is one line on why a state could not be set up.
func setupReason(err error) string {
	var step *states.StepError
	if errors.As(err, &step) {
		if step.Stub() {
			return "state set-up: " + step.Family + " is a stub (" + step.Method + " " + step.Path + " answered 501)"
		}
		return "state set-up: " + oneLine(step.Error())
	}
	return "state set-up: " + oneLine(err.Error())
}

// oneLine is s on one line, cut to a length a table holds.
func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 220 {
		s = s[:220] + "..."
	}
	return s
}
