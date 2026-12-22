// Package states is the registry of provider states for the contract tests
// (internal/contracts): the 54 situations the consumers' pacts and the golden
// masters name, such as "a daemon with two versions".
//
// A state is set up on a fresh service (fresh database, fresh volume), so it
// never cleans up. The default set-up of every state is in internal/contracts
// and seeds through the service's own HTTP API, as a publisher would: it
// knows no table of any family.
//
// A family adds to a state from its own package, in an init function (AGENTS.md,
// "Contract states"):
//
//	func init() {
//		// one more step after the default set-up: what HTTP cannot do
//		states.After("releaseorigin", "a release origin recorded for a version", func(c *states.Context, params map[string]string) error {
//			return Record(c.Ctx, c.Deps, origin) // no API writes this row
//		})
//		// or the whole state, in place of the default
//		states.Register("a release origin recorded for a version", func(c *states.Context) (map[string]string, error) { ... })
//	}
//
// A fixed publish time needs no step: a set-up request carries it in
// Request.At, and the service's test clock (Clock) is held there while the
// request runs. So a family must stamp a publish with Deps.Clock(), never with
// time.Now() or SQL now().
//
// The package holds no fixture and imports no test library, so a family may
// import it from code the binary links. Keep such a file small: SQL on the
// family's own tables, nothing else.
package states

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
)

// Context is the running service a state is set up on.
type Context struct {
	Ctx context.Context
	// URL is the service's address, behind the gate and the publish guard.
	URL string
	// Deps are the service's own: a family's step uses Deps.DB for SQL on
	// its own tables, and Deps.Volume when it must.
	Deps *app.Deps
	// Token returns a bearer of the test idp that holds this one role
	// ("qits:ci-run", "qits:admin", "qits:system", "qits:agent").
	Token func(role string) string
	// HTTP sends the requests; http.DefaultClient when nil.
	HTTP *http.Client
	// Clock is the service's clock (Deps.Now). A request with At holds it
	// at that time. Nil: the service runs on the real time, and a request
	// with At is an error.
	Clock *Clock
}

// Clock is the clock of the service under a contract test. It shows the real
// time until Set holds it at one instant. A state needs that for a fixed
// publish time ("publishedAt": "2026-02-03T09:30:00Z" in a recording): the
// wire has no way to set one, and must not get one.
//
// Only a test puts a Clock into Deps.Now. The binary never does.
type Clock struct {
	mu   sync.Mutex
	held time.Time
}

// Now is the held instant, else the real time. Give it to Deps.Now.
func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.held.IsZero() {
		return time.Now()
	}
	return c.held
}

// Set holds the clock at t. The zero time lets it run again.
func (c *Clock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.held = t
}

// MustTime reads an instant such as "2026-02-03T09:30:00Z" for Request.At.
// It panics on another form: the value is a constant of a set-up.
func MustTime(instant string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, instant)
	if err != nil {
		panic("states: not an instant: " + instant)
	}
	return t
}

// Request is one request of a set-up.
type Request struct {
	Method, Path string
	// Role is the caller's role; "qits:ci-run" when empty, since most
	// set-up requests publish.
	Role        string
	ContentType string
	Header      map[string]string
	Body        []byte
	// At holds the service's clock at this instant while the request runs:
	// the publish time of what the request publishes. Zero: the real time.
	At time.Time
}

// StepError is a set-up request that got another status than it wanted.
type StepError struct {
	// Family is the family that serves the request (FamilyOf).
	Family       string
	Method, Path string
	Status       int
	Want         []int
	Body         string
}

func (e *StepError) Error() string {
	body := e.Body
	if len(body) > 200 {
		body = body[:200] + "..."
	}
	return fmt.Sprintf("set-up %s %s (%s) answered %d, want %v: %s", e.Method, e.Path, e.Family, e.Status, e.Want, strings.TrimSpace(body))
}

// Stub reports whether the family's route is not built yet (501).
func (e *StepError) Stub() bool { return e.Status == http.StatusNotImplemented }

// Send sends r and returns the response with its body read.
func (c *Context) Send(r Request) (*http.Response, []byte, error) {
	if !r.At.IsZero() {
		if c.Clock == nil {
			return nil, nil, fmt.Errorf("states: %s %s wants the clock at %s, and the service has no test clock", r.Method, r.Path, r.At.Format(time.RFC3339))
		}
		// Set-up requests run one after the other, so the clock is free.
		c.Clock.Set(r.At)
		defer c.Clock.Set(time.Time{})
	}
	var body io.Reader
	if r.Body != nil {
		body = bytes.NewReader(r.Body)
	}
	req, err := http.NewRequestWithContext(c.Ctx, r.Method, c.URL+r.Path, body)
	if err != nil {
		return nil, nil, err
	}
	role := r.Role
	if role == "" {
		role = app.RoleCIRun
	}
	req.Header.Set("Authorization", "Bearer "+c.Token(role))
	if r.ContentType != "" {
		req.Header.Set("Content-Type", r.ContentType)
	}
	for k, v := range r.Header {
		// Not Header.Set: the X-Artifacts-Meta-* keys keep the spelling given.
		req.Header[k] = []string{v}
	}
	client := c.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	return res, raw, err
}

// Expect sends r and wants one of the statuses; another one is a *StepError.
func (c *Context) Expect(r Request, want ...int) ([]byte, error) {
	res, body, err := c.Send(r)
	if err != nil {
		return nil, err
	}
	for _, w := range want {
		if res.StatusCode == w {
			return body, nil
		}
	}
	return body, &StepError{Family: FamilyOf(r.Method, r.Path), Method: r.Method, Path: r.Path, Status: res.StatusCode, Want: want, Body: string(body)}
}

// Setup makes one state and returns its params, as the golden-master index
// records them (before freezing).
type Setup func(c *Context) (map[string]string, error)

// Step is one more step of a state, after its set-up.
type Step func(c *Context, params map[string]string) error

type entry struct {
	fallback Setup           // internal/contracts' port of the Java state
	own      Setup           // a family's replacement
	steps    []Step          // the families' extra steps
	stepped  map[string]bool // the families that added a step
	gaps     []Gap
}

var (
	mu       sync.Mutex
	registry = map[string]*entry{}
)

func at(name string) *entry {
	e := registry[name]
	if e == nil {
		e = &entry{}
		registry[name] = e
	}
	return e
}

// Default sets the default set-up of a state. Only internal/contracts calls
// it. Twice for one name is a programming error.
func Default(name string, s Setup) {
	mu.Lock()
	defer mu.Unlock()
	e := at(name)
	if e.fallback != nil {
		panic("states: two default set-ups of " + name)
	}
	e.fallback = s
}

// Register replaces the default set-up of a state with a family's own. Use
// it when the state cannot be made through HTTP at all. Twice for one name
// is a programming error.
func Register(name string, s Setup) {
	mu.Lock()
	defer mu.Unlock()
	e := at(name)
	if e.own != nil {
		panic("states: two families register " + name)
	}
	e.own = s
}

// After adds a family's step that runs after the state's set-up: what HTTP
// cannot do, such as a fixed publish time. family is the family's package
// name ("daemons"). Steps run in the order they were added.
func After(family, name string, s Step) {
	mu.Lock()
	defer mu.Unlock()
	e := at(name)
	e.steps = append(e.steps, s)
	if e.stepped == nil {
		e.stepped = map[string]bool{}
	}
	e.stepped[family] = true
}

// Gap is a part of a state that the default set-up cannot make through
// HTTP. The family that owns it closes it with After or Register.
type Gap struct {
	State, Family, What string
}

// NeedsFamily records a gap of the default set-up of a state. Only
// internal/contracts calls it.
func NeedsFamily(state, family, what string) {
	mu.Lock()
	defer mu.Unlock()
	e := at(state)
	e.gaps = append(e.gaps, Gap{State: state, Family: family, What: what})
}

// Gaps are the gaps no family has closed yet. A gap counts as closed when
// its family added a step to the state (After), or when a family registered
// the whole state (Register).
func Gaps() []Gap {
	mu.Lock()
	defer mu.Unlock()
	var out []Gap
	for _, e := range registry {
		if e.own != nil {
			continue
		}
		for _, g := range e.gaps {
			if !e.stepped[g.Family] {
				out = append(out, g)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Family != out[j].Family {
			return out[i].Family < out[j].Family
		}
		if out[i].State != out[j].State {
			return out[i].State < out[j].State
		}
		return out[i].What < out[j].What
	})
	return out
}

// Names are the states that have a set-up, sorted.
func Names() []string {
	mu.Lock()
	defer mu.Unlock()
	var out []string
	for name, e := range registry {
		if e.own != nil || e.fallback != nil {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// SetUp makes the named state on c: the family's own set-up, else the
// default, then every extra step.
func SetUp(c *Context, name string) (map[string]string, error) {
	mu.Lock()
	e := registry[name]
	var setup Setup
	var steps []Step
	if e != nil {
		setup = e.own
		if setup == nil {
			setup = e.fallback
		}
		steps = append(steps, e.steps...)
	}
	mu.Unlock()
	if setup == nil {
		return nil, fmt.Errorf("states: no provider state %q", name)
	}
	params, err := setup(c)
	if err != nil {
		return params, err
	}
	for _, step := range steps {
		if err := step(c, params); err != nil {
			return params, fmt.Errorf("states: a family's step of %q: %w", name, err)
		}
	}
	return params, nil
}

// FamilyOf names the family (the package under internal/) that serves a
// request, by its path: the owner of a failing contract check.
func FamilyOf(method, path string) string {
	if i := strings.IndexByte(path, '?'); i >= 0 {
		path = path[:i]
	}
	has := func(prefix string) bool {
		return path == strings.TrimSuffix(prefix, "/") || strings.HasPrefix(path, prefix)
	}
	switch {
	case has("/v2/"), path == "/token", has("/artifacts/token"):
		return "oci"
	case has("/artifacts/maven/"):
		return "maven"
	case has("/artifacts/npm/"):
		return "npm"
	case has("/artifacts/go/"):
		return "gomod"
	case has("/artifacts/docs/"), has("/docs/"):
		return "docs"
	case has("/artifacts/sboms/"):
		return "sbom"
	case has("/artifacts/daemons/"):
		return "daemons"
	case has("/artifacts/apk/"):
		return "apk"
	case has("/artifacts/content-hashes/"):
		return "contenthash"
	case has("/artifacts/api/gc/"):
		return "gc"
	case has("/artifacts/api/applications/"):
		return "purge"
	case has("/artifacts/api/migration/"):
		return "backfill"
	case has("/artifacts/api/release-origins"):
		return "releaseorigin"
	case has("/artifacts/api/inventory/"):
		return "inventory"
	case has("/artifacts/api/mirror/"):
		return "mirror"
	case has("/artifacts/q/"):
		return "apidocs"
	case has("/artifacts/api/store/"):
		return "explorer"
	case path == "/artifacts/api/repositories":
		return "repositories"
	case has("/artifacts/api/repositories/"):
		rest := strings.Split(strings.TrimPrefix(path, "/artifacts/api/repositories/"), "/")
		switch {
		case len(rest) == 1:
			return "repositories" // PUT .../{repo}
		case rest[1] == "blobs":
			return "blobs"
		}
		return "explorer"
	}
	return "unknown"
}
