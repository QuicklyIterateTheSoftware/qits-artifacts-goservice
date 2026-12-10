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
// publish guard, with the upstream off. Every provider state gets a fresh
// one (fresh database, fresh volume), so no state cleans up after another.
// One front server stays at one address and serves whichever is current, so
// the pact verifier talks to one URL.

// front is the provider's address.
type front struct {
	url     string
	current atomic.Pointer[backend]

	mu    sync.Mutex
	scope *scope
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
}

// seen is one answer, as the status report needs it.
type seen struct {
	method, path string
	status       int
	header       http.Header
}

func newFront(t *testing.T) *front {
	t.Helper()
	p := &front{}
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
	t.Cleanup(func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.scope != nil {
			p.scope.close()
		}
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

// setUp starts a fresh service, makes state on it and serves it. It returns
// the state's params. With an error the service is still served, so the
// request that follows shows what the service answers without the state.
func (p *front) setUp(t testing.TB, state string) (map[string]string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.scope != nil {
		p.scope.close()
	}
	p.scope = &scope{TB: t}
	p.last, p.setupErr = nil, nil
	ctx, cancel := context.WithCancel(context.Background())
	p.scope.Cleanup(cancel)
	clock := &states.Clock{}
	opts := testkit.Options{Families: families.All(), Now: clock.Now,
		// The recordings were made on the domain localhost (the Go module
		// prefix qits.localhost is in the params).
		Config: func(c *config.Config) { c.Domain = "localhost" }}
	var oldErr error
	if old, ok := stOldStores[state]; ok {
		var java http.Handler
		if java, oldErr = p.oldStore(t, ctx, old); oldErr == nil {
			opts.Java = java
		}
	}
	b := &backend{t: t, env: testkit.Start(p.scope, opts)}
	// Cancel again before the services stop: cleanups run last first, and
	// a set-up may hold a connection until ctx ends (the backfill lock).
	p.scope.Cleanup(cancel)
	p.current.Store(b)
	if oldErr != nil {
		p.setupErr = oldErr
		return nil, oldErr
	}
	params, err := states.SetUp(&states.Context{Ctx: ctx, URL: b.env.URL, Deps: b.env.Deps, Token: b.token, Clock: clock}, state)
	p.setupErr = err
	return params, err
}

// stOldStore is the old Java service of a state that needs the upstream on
// (the backfill states). A second service of this code stands in for it,
// as in the backfill's own tests: it has the Java service's wire and list
// APIs.
type stOldStore struct {
	// seed publishes what the old store holds, through its HTTP API.
	seed func(old *states.Context) error
	// refuse, when set, makes the old store answer 500 to every path that
	// contains it.
	refuse string
}

// stOldStores are the states with an old store, by name.
var stOldStores = map[string]stOldStore{}

// javaStandIn is the old store as the service under test reaches it: it
// takes the service's own bearer and asks the stand-in with a qits:system
// bearer of the stand-in's idp.
type javaStandIn struct {
	env    *testkit.Env
	system string
	refuse string
}

func (j *javaStandIn) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if j.refuse != "" && strings.Contains(r.URL.Path, j.refuse) {
		http.Error(w, "the old store refuses this path", http.StatusInternalServerError)
		return
	}
	// The census is the Java service's own migration API, which this code
	// does not serve. The stand-in lists nothing, so a release finds
	// nothing to verify or forget.
	if r.URL.Path == "/artifacts/api/migration/census" {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"items":[],"nextCursor":null}`))
		return
	}
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+j.system)
	j.env.Handler.ServeHTTP(w, r)
}

// oldStore starts the stand-in of the old Java service in the current
// scope and seeds it.
func (p *front) oldStore(t testing.TB, ctx context.Context, old stOldStore) (http.Handler, error) {
	clock := &states.Clock{}
	b := &backend{t: t, env: testkit.Start(p.scope, testkit.Options{Families: families.All(), Now: clock.Now,
		Config: func(c *config.Config) { c.Domain = "localhost" }})}
	if old.seed != nil {
		if err := old.seed(&states.Context{Ctx: ctx, URL: b.env.URL, Deps: b.env.Deps, Token: b.token, Clock: clock}); err != nil {
			return nil, fmt.Errorf("the old store: %w", err)
		}
	}
	return &javaStandIn{env: b.env, system: b.token(app.RoleSystem), refuse: old.refuse}, nil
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
// a service each.
type scope struct {
	testing.TB
	mu       sync.Mutex
	cleanups []func()
}

func (s *scope) Cleanup(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cleanups = append(s.cleanups, f)
}

func (s *scope) TempDir() string {
	dir, err := os.MkdirTemp(s.TB.TempDir(), "state")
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
