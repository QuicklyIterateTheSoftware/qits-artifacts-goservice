package contenthash_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/contenthash"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const (
	hashC = "v1:sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	hashD = "v1:sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
)

// registry is a registry family in a test: the versions it holds per name.
// Its order compares dotted numbers, which is enough for calver.
type registry struct {
	mu       sync.Mutex
	versions map[string][]string
	fail     error
}

func (g *registry) add(name string, versions ...string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.versions == nil {
		g.versions = map[string][]string{}
	}
	g.versions[name] = append(g.versions[name], versions...)
}

func (g *registry) Versions(_ context.Context, _ *app.Deps, name string) ([]string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.versions[name]...), g.fail
}

func (g *registry) Has(ctx context.Context, d *app.Deps, name, version string) (bool, error) {
	all, err := g.Versions(ctx, d, name)
	for _, v := range all {
		if v == version {
			return true, err
		}
	}
	return false, err
}

func (g *registry) Less(a, b string) bool {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(as) && i < len(bs); i++ {
		x, _ := strconv.Atoi(as[i])
		y, _ := strconv.Atoi(bs[i])
		if x != y {
			return x < y
		}
	}
	return len(as) < len(bs)
}

// provide registers a test registry for each ecosystem and removes them
// when the test ends. The registries are package-level: no parallel tests.
func provide(t *testing.T, ecosystems ...string) map[string]*registry {
	out := map[string]*registry{}
	for _, e := range ecosystems {
		out[e] = &registry{}
		contenthash.Provide(e, out[e])
	}
	t.Cleanup(func() {
		for _, e := range []string{contenthash.Maven, contenthash.NPM, contenthash.Go} {
			contenthash.Provide(e, nil)
		}
	})
	return out
}

// java is a Java service that answers the content-hash route from a table.
type java struct {
	mu      sync.Mutex
	answers map[string]string // decoded path -> JSON body
	status  int               // when set, every answer has this status
	asked   atomic.Int32
	bearer  atomic.Value
}

func (j *java) set(path, body string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.answers == nil {
		j.answers = map[string]string{}
	}
	j.answers[path] = body
}

func (j *java) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	j.asked.Add(1)
	j.bearer.Store(r.Header.Get("Authorization"))
	j.mu.Lock()
	body, ok := j.answers[r.URL.Path]
	status := j.status
	j.mu.Unlock()
	switch {
	case status != 0:
		w.WriteHeader(status)
	case !ok:
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(404)
		w.Write([]byte("no such version"))
	default:
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Write([]byte(body))
	}
}

func start(t *testing.T, old http.Handler) *testkit.Env {
	return testkit.Start(t, testkit.Options{Families: []app.Family{repositories.Family(), contenthash.Family()}, Java: old})
}

func record(t *testing.T, env *testkit.Env, ecosystem, name, version, value string) {
	t.Helper()
	if err := contenthash.Record(t.Context(), env.Deps, upstream.Caller{}, contenthash.Entry{Ecosystem: ecosystem, Name: name, Version: version, Value: value}); err != nil {
		t.Fatalf("record %s %s@%s: %v", ecosystem, name, version, err)
	}
}

func wantText(t *testing.T, what string, res *http.Response, body string, status int, text string) {
	t.Helper()
	if res.StatusCode != status || body != text {
		t.Errorf("%s: %d %q, want %d %q", what, res.StatusCode, body, status, text)
		return
	}
	if got := res.Header.Get("Content-Type"); got != "text/plain; charset=utf-8" {
		t.Errorf("%s: Content-Type %q", what, got)
	}
}

func wantJSON(t *testing.T, what string, res *http.Response, body, want string) {
	t.Helper()
	if res.StatusCode != 200 || body != want {
		t.Errorf("%s: %d %s, want 200 %s", what, res.StatusCode, body, want)
		return
	}
	if res.Header.Get("Content-Type") != "application/json; charset=utf-8" || res.Header.Get("Cache-Control") != "no-store" ||
		res.Header.Get("Content-Length") != strconv.Itoa(len(want)) {
		t.Errorf("%s: headers %v", what, res.Header)
	}
}

// Every row of the status table of the read route, with the upstream off.
func TestReadRoute(t *testing.T) {
	env := start(t, nil)
	regs := provide(t, contenthash.Maven, contenthash.NPM, contenthash.Go)
	regs[contenthash.Maven].add("eu.wohlben.qits:lib", "1.0", "2.0", "10.0")
	regs[contenthash.NPM].add("@qits/ui", "1.0.0")
	regs[contenthash.NPM].add("left-pad", "1.0.0", "1.2.0")
	regs[contenthash.Go].add("qits.wohlben.eu/x/y", "v0.20261204.1")
	record(t, env, "maven", "eu.wohlben.qits:lib", "2.0", hashC)
	record(t, env, "npm", "@qits/ui", "1.0.0", hashD)
	record(t, env, "go", "qits.wohlben.eu/x/y", "v0.20261204.1", hashC)
	agent := env.Idp.Agent(t)
	const base = "/artifacts/content-hashes"

	for _, c := range []struct {
		name, path string
		status     int
		body       string
	}{
		{"a version with a hash", "/maven/eu.wohlben.qits:lib/-/2.0", 200, `{"ecosystem":"maven","name":"eu.wohlben.qits:lib","version":"2.0","contentHash":"` + hashC + `"}`},
		{"a version without a hash: an explicit null", "/maven/eu.wohlben.qits:lib/-/1.0", 200, `{"ecosystem":"maven","name":"eu.wohlben.qits:lib","version":"1.0","contentHash":null}`},
		{"newest is the highest by the registry's order, not by string", "/maven/eu.wohlben.qits:lib/-/newest", 200, `{"ecosystem":"maven","name":"eu.wohlben.qits:lib","version":"10.0","contentHash":null}`},
		{"the colon percent-encoded", "/maven/eu.wohlben.qits%3Alib/-/2.0", 200, `{"ecosystem":"maven","name":"eu.wohlben.qits:lib","version":"2.0","contentHash":"` + hashC + `"}`},
		{"the colon percent-encoded, lower hex", "/maven/eu.wohlben.qits%3alib/-/2.0", 200, `{"ecosystem":"maven","name":"eu.wohlben.qits:lib","version":"2.0","contentHash":"` + hashC + `"}`},
		{"a scoped npm name, literal", "/npm/@qits/ui/-/1.0.0", 200, `{"ecosystem":"npm","name":"@qits/ui","version":"1.0.0","contentHash":"` + hashD + `"}`},
		{"a scoped npm name, the at sign encoded", "/npm/%40qits/ui/-/1.0.0", 200, `{"ecosystem":"npm","name":"@qits/ui","version":"1.0.0","contentHash":"` + hashD + `"}`},
		{"a scoped npm name, mixed", "/npm/@qits%2fui/-/newest", 200, `{"ecosystem":"npm","name":"@qits/ui","version":"1.0.0","contentHash":"` + hashD + `"}`},
		{"npm newest without a hash", "/npm/left-pad/-/newest", 200, `{"ecosystem":"npm","name":"left-pad","version":"1.2.0","contentHash":null}`},
		{"a go module path", "/go/qits.wohlben.eu/x/y/-/newest", 200, `{"ecosystem":"go","name":"qits.wohlben.eu/x/y","version":"v0.20261204.1","contentHash":"` + hashC + `"}`},
		{"no such version", "/maven/eu.wohlben.qits:lib/-/3.0", 404, "no such version: maven eu.wohlben.qits:lib@3.0"},
		{"no such package", "/npm/absent/-/1.0.0", 404, "no such version: npm absent@1.0.0"},
		{"newest of nothing", "/npm/absent/-/newest", 404, "no version of npm absent is published"},
		{"a hash recorded for a version the registry does not hold", "/npm/ghost/-/1.0.0", 404, "no such version: npm ghost@1.0.0"},
		{"a maven name without a colon", "/maven/lib/-/1.0", 404, "not a maven groupId:artifactId: lib"},
		{"a maven name with two colons", "/maven/a:b:c/-/1.0", 404, "not a maven groupId:artifactId: a:b:c"},
		{"a maven name that ends in a colon", "/maven/a:/-/1.0", 404, "not a maven groupId:artifactId: a:"},
		{"a maven name with a slash", "/maven/a:b/c/-/newest", 404, "not a maven groupId:artifactId: a:b/c"},
		{"an unknown ecosystem", "/docker/name/-/1.0", 404, "not a route this content-hash surface serves: " + base + "/docker/name/-/1.0"},
		{"no version", "/npm/left-pad", 404, "not a route this content-hash surface serves: " + base + "/npm/left-pad"},
		{"a segment that starts with a dash", "/npm/-x/-/1.0.0", 404, "not a route this content-hash surface serves: " + base + "/npm/-x/-/1.0.0"},
		{"five name segments", "/go/a/b/c/d/e/-/v1.0.0", 404, "not a route this content-hash surface serves: " + base + "/go/a/b/c/d/e/-/v1.0.0"},
		{"a bad version", "/npm/left-pad/-/_1", 404, "not a route this content-hash surface serves: " + base + "/npm/left-pad/-/_1"},
		{"the bare mount", "", 404, "not a route this content-hash surface serves: " + base},
		{"the mount with a slash", "/", 404, "not a route this content-hash surface serves: " + base + "/"},
	} {
		res, body := env.Request(t, "GET", base+c.path, agent, "")
		if c.status == 200 {
			wantJSON(t, c.name, res, body, c.body)
		} else {
			wantText(t, c.name, res, body, c.status, c.body)
		}
	}
	// The ledger alone does not make a version exist: the registry decides.
	record(t, env, "npm", "ghost", "1.0.0", hashC)
	if res, body := env.Request(t, "GET", base+"/npm/ghost/-/1.0.0", agent, ""); res.StatusCode != 404 {
		t.Errorf("the ledger alone made a version exist: %d %s", res.StatusCode, body)
	}

	// Encoded spellings of a name, through the gate, as pact-js sends them.
	for _, c := range []struct {
		name, path string
		status     int
		body       string
	}{
		{"a scoped npm name, all encoded", "/npm/%40qits%2Fui/-/1.0.0", 200, `{"ecosystem":"npm","name":"@qits/ui","version":"1.0.0","contentHash":"` + hashD + `"}`},
		{"a go module path with encoded slashes", "/go/qits.wohlben.eu%2fx%2Fy/-/newest", 200, `{"ecosystem":"go","name":"qits.wohlben.eu/x/y","version":"v0.20261204.1","contentHash":"` + hashC + `"}`},
		{"an encoded separator is no separator", "/npm/left-pad%2F-%2F1.0.0", 404, "not a route this content-hash surface serves: " + base + "/npm/left-pad%2F-%2F1.0.0"},
		// The gate refuses a dot segment behind an escaped slash before any route.
		{"an encoded dot segment", "/npm/a%2F..%2Fb/-/1.0.0", 400, "The path holds a dot segment or an escaped slash.\n"},
	} {
		res, body := env.Request(t, "GET", base+c.path, agent, "")
		if c.status == 200 {
			wantJSON(t, c.name, res, body, c.body)
		} else if res.StatusCode != c.status || body != c.body {
			t.Errorf("%s: %d %q, want %d %q", c.name, res.StatusCode, body, c.status, c.body)
		}
	}
	// Without the gate the family itself knows no such route.
	mux := http.NewServeMux()
	contenthash.Register(mux, env.Deps)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", base+"/npm/a%2F..%2Fb/-/1.0.0", nil))
	if want := "not a route this content-hash surface serves: " + base + "/npm/a%2F..%2Fb/-/1.0.0"; w.Code != 404 || w.Body.String() != want {
		t.Errorf("an encoded dot segment, no gate: %d %q", w.Code, w.Body.String())
	}

	// A segment of 128 characters is the longest; an encoded colon counts once.
	long := "a" + strings.Repeat("b", 126)
	regs[contenthash.NPM].add(long+":", "1.0.0")
	if res, _ := env.Request(t, "GET", base+"/npm/"+long+"%3A/-/1.0.0", agent, ""); res.StatusCode != 200 {
		t.Errorf("a segment of 128 characters with an encoded colon: %d", res.StatusCode)
	}
	if res, _ := env.Request(t, "GET", base+"/npm/"+long+"bb/-/1.0.0", agent, ""); res.StatusCode != 404 {
		t.Errorf("a segment of 129 characters: %d", res.StatusCode)
	}

	// HEAD: the same headers, no body.
	res, body := env.Request(t, "HEAD", base+"/maven/eu.wohlben.qits:lib/-/2.0", agent, "")
	want := `{"ecosystem":"maven","name":"eu.wohlben.qits:lib","version":"2.0","contentHash":"` + hashC + `"}`
	if res.StatusCode != 200 || body != "" || res.Header.Get("Content-Length") != strconv.Itoa(len(want)) ||
		res.Header.Get("Content-Type") != "application/json; charset=utf-8" || res.Header.Get("Cache-Control") != "no-store" {
		t.Errorf("HEAD: %d %q %v", res.StatusCode, body, res.Header)
	}
	if res, _ := env.Request(t, "HEAD", base+"/maven/eu.wohlben.qits:lib/-/3.0", agent, ""); res.StatusCode != 404 {
		t.Errorf("HEAD of no version: %d", res.StatusCode)
	}

	// No DELETE rule and no PUT route: the catch-all 404, for every role.
	for _, method := range []string{"DELETE", "PUT", "POST", "PATCH"} {
		for _, bearer := range []string{agent, env.Idp.CIRun(t)} {
			res, body := env.Request(t, method, base+"/maven/eu.wohlben.qits:lib/-/2.0", bearer, "")
			wantText(t, method, res, body, 404, "not a route this content-hash surface serves: "+base+"/maven/eu.wohlben.qits:lib/-/2.0")
		}
	}
	// The gate asks for a credential.
	if res, _ := env.Request(t, "GET", base+"/maven/eu.wohlben.qits:lib/-/2.0", "", ""); res.StatusCode != 401 {
		t.Errorf("no credential: %d", res.StatusCode)
	}

	// A failure is a 500, never a 404.
	regs[contenthash.NPM].fail = errors.New("the database is away")
	for _, path := range []string{"/npm/left-pad/-/1.0.0", "/npm/left-pad/-/newest", "/npm/absent/-/newest"} {
		res, body := env.Request(t, "GET", base+path, agent, "")
		wantText(t, "a failing registry on "+path, res, body, 500, "internal content-hash store error")
	}
}

// The routes the shared route test listed for this family.
func TestRoutesOfTheJavaService(t *testing.T) {
	env := start(t, nil)
	regs := provide(t, contenthash.Maven, contenthash.NPM)
	regs[contenthash.Maven].add("eu.wohlben.qits:lib", "1.0")
	regs[contenthash.NPM].add("left-pad", "1.0.0")
	read := env.Idp.Agent(t)
	for _, line := range []string{
		"GET /artifacts/content-hashes/maven/eu.wohlben.qits:lib/-/1.0",
		"HEAD /artifacts/content-hashes/maven/eu.wohlben.qits:lib/-/1.0",
		"GET /artifacts/content-hashes/npm/left-pad/-/newest",
	} {
		method, path, _ := strings.Cut(line, " ")
		if res, body := env.Request(t, method, path, read, ""); res.StatusCode != 200 {
			t.Errorf("%s: %d %s", line, res.StatusCode, body)
		}
	}
}

// The Java service's golden masters, replayed: the body must match the
// committed file byte for byte (key order, null against absent).
func TestGoldenMasters(t *testing.T) {
	raw, err := os.ReadFile("testdata/index.json")
	if err != nil {
		t.Fatal(err)
	}
	var index struct {
		States []struct {
			Name, Slug string
			Params     map[string]string
			Operations []struct {
				OperationID  string `json:"operationId"`
				Method, Path string
				Status       int
				File         string
			}
		}
	}
	if err := json.Unmarshal(raw, &index); err != nil {
		t.Fatal(err)
	}
	if len(index.States) != 3 {
		t.Fatalf("states in testdata/index.json: %d, want 3", len(index.States))
	}
	replayed := 0
	for _, state := range index.States {
		env := start(t, nil)
		regs := provide(t, contenthash.Maven, contenthash.NPM, contenthash.Go)
		p := state.Params
		switch state.Name {
		case "a content hash recorded for the coordinate", "a content hash recorded for an npm package":
			// As the Java state does it: a publish with the header.
			regs[p["type"]].add(p["name"], p["version"])
			record(t, env, p["type"], p["name"], p["version"], hashC)
		case "no maven artifact published at the version":
		default:
			t.Fatalf("unknown state %q", state.Name)
		}
		for _, op := range state.Operations {
			path := op.Path
			for k, v := range p {
				path = strings.ReplaceAll(path, "{"+k+"}", v)
			}
			res, body := env.Request(t, op.Method, path, env.Idp.Admin(t), "")
			if res.StatusCode != op.Status {
				t.Errorf("%s / %s: status %d, want %d (%s)", state.Slug, op.OperationID, res.StatusCode, op.Status, body)
				continue
			}
			replayed++
			if op.File == "" {
				continue
			}
			want, err := os.ReadFile("testdata/" + op.File)
			if err != nil {
				t.Fatal(err)
			}
			var pretty bytes.Buffer
			if err := json.Indent(&pretty, []byte(body), "", "  "); err != nil {
				t.Fatalf("%s / %s: not JSON: %s", state.Slug, op.OperationID, body)
			}
			if got := pretty.String() + "\n"; got != string(want) {
				t.Errorf("%s / %s:\n got %s\nwant %s", state.Slug, op.OperationID, got, want)
			}
		}
	}
	if replayed != 6 {
		t.Errorf("replayed %d operations, want 6", replayed)
	}
}

func TestRecord(t *testing.T) {
	env := start(t, nil)
	ctx, d := t.Context(), env.Deps
	e := contenthash.Entry{Ecosystem: "maven", Name: "eu.wohlben.qits:lib", Version: "1.0", Value: hashC}
	if err := contenthash.Record(ctx, d, upstream.Caller{}, e); err != nil {
		t.Fatalf("the first value: %v", err)
	}
	if err := contenthash.Record(ctx, d, upstream.Caller{}, e); err != nil {
		t.Errorf("the same value again: %v", err)
	}
	other := e
	other.Value = hashD
	var conflict *contenthash.ConflictError
	err := contenthash.Record(ctx, d, upstream.Caller{}, other)
	if !errors.As(err, &conflict) || err.Error() != "eu.wohlben.qits:lib@1.0 already records content hash "+hashC+"; this upload says "+hashD {
		t.Errorf("another value: %v", err)
	}
	if v, found, err := contenthash.Lookup(ctx, d.DB, "maven", "maven", "eu.wohlben.qits:lib", "1.0"); err != nil || !found || v != hashC {
		t.Errorf("the first value did not stay: %q %v %v", v, found, err)
	}
	if _, found, _ := contenthash.Lookup(ctx, d.DB, "maven", "maven", "eu.wohlben.qits:lib", "2.0"); found {
		t.Error("a version nobody recorded has a hash")
	}
	// The same name in another ecosystem is another row.
	if err := contenthash.Record(ctx, d, upstream.Caller{}, contenthash.Entry{Ecosystem: "npm", Name: "eu.wohlben.qits:lib", Version: "1.0", Value: hashD}); err != nil {
		t.Errorf("npm: %v", err)
	}
	bad := e
	bad.Value = "sha256:abc"
	if err := contenthash.Record(ctx, d, upstream.Caller{}, bad); !errors.Is(err, contenthash.ErrMalformed) {
		t.Errorf("a malformed value: %v", err)
	}

	// Delete, for the GC: the version may then record a new value.
	record(t, env, "maven", "eu.wohlben.qits:lib", "2.0", hashC)
	if list, err := contenthash.List(ctx, d.DB, "maven", "maven", "eu.wohlben.qits:lib"); err != nil || len(list) != 2 || list[0].Version != "1.0" || list[1].Value != hashC {
		t.Errorf("list: %v %v", list, err)
	}
	if gone, err := contenthash.Delete(ctx, d.DB, "maven", "maven", "eu.wohlben.qits:lib", "1.0"); err != nil || !gone {
		t.Errorf("delete: %v %v", gone, err)
	}
	if gone, _ := contenthash.Delete(ctx, d.DB, "maven", "maven", "eu.wohlben.qits:lib", "1.0"); gone {
		t.Error("a second delete found a row")
	}
	if err := contenthash.Record(ctx, d, upstream.Caller{}, other); err != nil {
		t.Errorf("a new value after the delete: %v", err)
	}
	if n, err := contenthash.DeletePackage(ctx, d.DB, "maven", "maven", "eu.wohlben.qits:lib"); err != nil || n != 2 {
		t.Errorf("delete package: %d %v", n, err)
	}
	if _, found, _ := contenthash.Lookup(ctx, d.DB, "npm", "npm", "eu.wohlben.qits:lib", "1.0"); !found {
		t.Error("deleting the maven package took the npm row")
	}
}

func TestValid(t *testing.T) {
	for value, want := range map[string]bool{
		hashC:                                   true,
		"v12:blake3-256:0":                      true,
		"v1:sha256:" + strings.Repeat("a", 128): true,
		"v1:sha256:" + strings.Repeat("a", 129): false,
		"":                                      false,
		"sha256:abc":                            false,
		"v1:sha256:":                            false,
		"v1:SHA256:abc":                         false,
		"v1:sha256:ABC":                         false,
		"V1:sha256:abc":                         false,
		"v:sha256:abc":                          false,
		"v1:sha256:abc\n":                       false,
		" v1:sha256:abc":                        false,
	} {
		if got := contenthash.Valid(value); got != want {
			t.Errorf("Valid(%q) = %v", value, got)
		}
	}
	if got := contenthash.MalformedMessage("nope"); got != "X-Artifacts-Content-Hash 'nope' is not v<n>:<alg>:<hex>" {
		t.Errorf("message: %s", got)
	}
	if contenthash.Header != "X-Artifacts-Content-Hash" {
		t.Error("header")
	}
}

// Two processes record different hashes for one version at the same
// moment: one wins, the other gets the conflict, and the row is the winner's.
func TestTwoWriters(t *testing.T) {
	env := start(t, nil)
	second := *env.Deps // the other process: its own Deps on the same database
	for round := range 40 {
		version := "1." + strconv.Itoa(round)
		values := []string{hashC, hashD}
		errs := make([]error, 2)
		var wg sync.WaitGroup
		begin := make(chan struct{})
		for i, d := range []*app.Deps{env.Deps, &second} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-begin
				errs[i] = contenthash.Record(context.Background(), d, upstream.Caller{}, contenthash.Entry{Ecosystem: "go", Name: "qits.wohlben.eu/x", Version: version, Value: values[i]})
			}()
		}
		close(begin)
		wg.Wait()
		stored, found, err := contenthash.Lookup(t.Context(), env.Pool, "go", "go", "qits.wohlben.eu/x", version)
		if err != nil || !found {
			t.Fatalf("round %d: no row: %v", round, err)
		}
		won := 0
		for i, err := range errs {
			var conflict *contenthash.ConflictError
			switch {
			case err == nil:
				won++
				if stored != values[i] {
					t.Errorf("round %d: writer %d won and the row holds the other value", round, i)
				}
			case errors.As(err, &conflict):
				if conflict.Stored != stored || conflict.New != values[i] {
					t.Errorf("round %d: conflict %+v, row %s", round, conflict, stored)
				}
			default:
				t.Errorf("round %d: writer %d: %v", round, i, err)
			}
		}
		if won != 1 {
			t.Errorf("round %d: %d winners", round, won)
		}
	}
}

const javaBase = "/artifacts/content-hashes"

func TestUpstream(t *testing.T) {
	old := &java{}
	env := start(t, old)
	regs := provide(t, contenthash.Maven, contenthash.NPM)
	agent := env.Idp.Agent(t)
	ctx, d := t.Context(), env.Deps
	get := func(path string) (*http.Response, string) { return env.Request(t, "GET", javaBase+path, agent, "") }
	local := func(eco, name, version string) (string, bool) {
		v, found, err := contenthash.Lookup(ctx, d.DB, eco, eco, name, version)
		if err != nil {
			t.Fatal(err)
		}
		return v, found
	}

	// A version only the Java service has: its answer, and the hash is copied.
	old.set(javaBase+"/npm/@qits/old/-/1.0.0", `{"ecosystem":"npm","name":"@qits/old","version":"1.0.0","contentHash":"`+hashC+`"}`)
	old.set(javaBase+"/npm/@qits/old/-/newest", `{"ecosystem":"npm","name":"@qits/old","version":"1.0.0","contentHash":"`+hashC+`"}`)
	res, body := get("/npm/@qits%2Fold/-/1.0.0")
	wantJSON(t, "a version of the Java store", res, body, `{"ecosystem":"npm","name":"@qits/old","version":"1.0.0","contentHash":"`+hashC+`"}`)
	// The service's own bearer goes there, never the caller's.
	if got := old.bearer.Load(); got != "Bearer "+env.Idp.Own(t) || got == "Bearer "+agent {
		t.Errorf("the Java service did not get the service's own bearer: %v", got)
	}
	if v, found := local("npm", "@qits/old", "1.0.0"); !found || v != hashC {
		t.Errorf("the Java hash was not copied: %q %v", v, found)
	}
	res, body = get("/npm/@qits/old/-/newest")
	wantJSON(t, "newest of the Java store", res, body, `{"ecosystem":"npm","name":"@qits/old","version":"1.0.0","contentHash":"`+hashC+`"}`)
	// Absent here and there: the plain 404s.
	res, body = get("/npm/absent/-/1.0.0")
	wantText(t, "absent everywhere", res, body, 404, "no such version: npm absent@1.0.0")
	res, body = get("/npm/absent/-/newest")
	wantText(t, "newest, absent everywhere", res, body, 404, "no version of npm absent is published")

	// A version copied here on a read (the registry has it), its hash only in
	// the Java ledger: the read finds it, copies it, and then is local.
	regs[contenthash.Maven].add("eu.wohlben.qits:copied", "1.0")
	old.set(javaBase+"/maven/eu.wohlben.qits:copied/-/1.0", `{"ecosystem":"maven","name":"eu.wohlben.qits:copied","version":"1.0","contentHash":"`+hashD+`"}`)
	res, body = get("/maven/eu.wohlben.qits:copied/-/1.0")
	wantJSON(t, "a copied version", res, body, `{"ecosystem":"maven","name":"eu.wohlben.qits:copied","version":"1.0","contentHash":"`+hashD+`"}`)
	before := old.asked.Load()
	res, body = get("/maven/eu.wohlben.qits:copied/-/1.0")
	wantJSON(t, "a copied version, again", res, body, `{"ecosystem":"maven","name":"eu.wohlben.qits:copied","version":"1.0","contentHash":"`+hashD+`"}`)
	if old.asked.Load() != before {
		t.Error("the second read of a copied hash asked the Java service again")
	}

	// A version here that Java does not know, without a hash: null.
	regs[contenthash.Maven].add("eu.wohlben.qits:new", "3.0")
	res, body = get("/maven/eu.wohlben.qits:new/-/3.0")
	wantJSON(t, "a new version without a hash", res, body, `{"ecosystem":"maven","name":"eu.wohlben.qits:new","version":"3.0","contentHash":null}`)

	// Newest is the higher of both stores.
	regs[contenthash.Maven].add("eu.wohlben.qits:both", "2.0")
	record(t, env, "maven", "eu.wohlben.qits:both", "2.0", hashC)
	old.set(javaBase+"/maven/eu.wohlben.qits:both/-/newest", `{"ecosystem":"maven","name":"eu.wohlben.qits:both","version":"10.0","contentHash":"`+hashD+`"}`)
	res, body = get("/maven/eu.wohlben.qits:both/-/newest")
	wantJSON(t, "newest, Java is higher", res, body, `{"ecosystem":"maven","name":"eu.wohlben.qits:both","version":"10.0","contentHash":"`+hashD+`"}`)
	old.set(javaBase+"/maven/eu.wohlben.qits:both/-/newest", `{"ecosystem":"maven","name":"eu.wohlben.qits:both","version":"1.5","contentHash":"`+hashD+`"}`)
	res, body = get("/maven/eu.wohlben.qits:both/-/newest")
	wantJSON(t, "newest, this store is higher", res, body, `{"ecosystem":"maven","name":"eu.wohlben.qits:both","version":"2.0","contentHash":"`+hashC+`"}`)
	old.set(javaBase+"/maven/eu.wohlben.qits:both/-/newest", `{"ecosystem":"maven","name":"eu.wohlben.qits:both","version":"2.0","contentHash":null}`)
	res, body = get("/maven/eu.wohlben.qits:both/-/newest")
	wantJSON(t, "newest, the same version on both sides", res, body, `{"ecosystem":"maven","name":"eu.wohlben.qits:both","version":"2.0","contentHash":"`+hashC+`"}`)

	// Record against a hash that lives only in the Java ledger: the conflict,
	// and the Java value is the one that stays.
	old.set(javaBase+"/npm/legacy/-/4.0.0", `{"ecosystem":"npm","name":"legacy","version":"4.0.0","contentHash":"`+hashC+`"}`)
	who := upstream.Service()
	var conflict *contenthash.ConflictError
	err := contenthash.Record(ctx, d, who, contenthash.Entry{Ecosystem: "npm", Name: "legacy", Version: "4.0.0", Value: hashD})
	if !errors.As(err, &conflict) || conflict.Stored != hashC {
		t.Errorf("a record over a Java-only hash: %v", err)
	}
	if err := contenthash.Record(ctx, d, who, contenthash.Entry{Ecosystem: "npm", Name: "legacy", Version: "4.0.0", Value: hashC}); err != nil {
		t.Errorf("the same value as the Java ledger: %v", err)
	}
	if v, _ := local("npm", "legacy", "4.0.0"); v != hashC {
		t.Errorf("the Java value did not stay: %q", v)
	}
	// Java knows the version without a hash, or not at all: a plain insert.
	old.set(javaBase+"/npm/legacy/-/5.0.0", `{"ecosystem":"npm","name":"legacy","version":"5.0.0","contentHash":null}`)
	for _, version := range []string{"5.0.0", "6.0.0"} {
		if err := contenthash.Record(ctx, d, who, contenthash.Entry{Ecosystem: "npm", Name: "legacy", Version: version, Value: hashD}); err != nil {
			t.Errorf("record %s: %v", version, err)
		}
	}

	// The Java service is down: a 502 for what this store cannot answer
	// alone, never a 404; and Record writes nothing.
	old.mu.Lock()
	old.status = 503
	old.mu.Unlock()
	for _, c := range []struct{ path, version string }{
		{"/npm/absent/-/1.0.0", "npm absent@1.0.0"}, {"/npm/absent/-/newest", "npm absent@newest"},
		{"/maven/eu.wohlben.qits:new/-/3.0", "maven eu.wohlben.qits:new@3.0"},
	} {
		d.Upstream.Resume()
		res, body := get(c.path)
		wantText(t, "Java is down, "+c.path, res, body, 502, "the Java artifact service did not answer, and this store cannot answer alone for "+c.version)
	}
	// What is held here answers: a HEAD of a local version, the newest here.
	d.Upstream.Resume()
	if res, _ := env.Request(t, "HEAD", javaBase+"/maven/eu.wohlben.qits:new/-/3.0", agent, ""); res.StatusCode != 200 {
		t.Errorf("Java is down, HEAD of a local version: %d", res.StatusCode)
	}
	d.Upstream.Resume()
	res, body = get("/maven/eu.wohlben.qits:both/-/newest")
	wantJSON(t, "Java is down, newest", res, body, `{"ecosystem":"maven","name":"eu.wohlben.qits:both","version":"2.0","contentHash":"`+hashC+`"}`)
	if err := contenthash.Record(ctx, d, who, contenthash.Entry{Ecosystem: "npm", Name: "legacy", Version: "7.0.0", Value: hashD}); err == nil {
		t.Error("a record passed while the Java service could not be asked")
	}
	if _, found := local("npm", "legacy", "7.0.0"); found {
		t.Error("a record was written while the Java service could not be asked")
	}
	// What is fully local needs no Java: it still answers.
	res, body = get("/maven/eu.wohlben.qits:copied/-/1.0")
	wantJSON(t, "local while Java is down", res, body, `{"ecosystem":"maven","name":"eu.wohlben.qits:copied","version":"1.0","contentHash":"`+hashD+`"}`)
}

// An ecosystem whose family did not call Provide.
func TestWithoutARegistry(t *testing.T) {
	provide(t) // none; removes what is left at the end
	t.Run("the upstream is off: fail closed", func(t *testing.T) {
		env := start(t, nil)
		record(t, env, "go", "qits.wohlben.eu/x", "v1.0.0", hashC)
		for _, path := range []string{"/go/qits.wohlben.eu/x/-/v1.0.0", "/go/qits.wohlben.eu/x/-/newest", "/go/absent/-/newest"} {
			res, body := env.Request(t, "GET", javaBase+path, env.Idp.Agent(t), "")
			wantText(t, path, res, body, 500, "internal content-hash store error")
		}
	})
	t.Run("the upstream is on: the Java service answers", func(t *testing.T) {
		old := &java{}
		env := start(t, old)
		old.set(javaBase+"/go/qits.wohlben.eu/x/-/newest", `{"ecosystem":"go","name":"qits.wohlben.eu/x","version":"v1.0.0","contentHash":"`+hashC+`"}`)
		old.set(javaBase+"/go/qits.wohlben.eu/x/-/v0.9.0", `{"ecosystem":"go","name":"qits.wohlben.eu/x","version":"v0.9.0","contentHash":null}`)
		res, body := env.Request(t, "GET", javaBase+"/go/qits.wohlben.eu/x/-/newest", env.Idp.Agent(t), "")
		wantJSON(t, "newest", res, body, `{"ecosystem":"go","name":"qits.wohlben.eu/x","version":"v1.0.0","contentHash":"`+hashC+`"}`)
		res, body = env.Request(t, "GET", javaBase+"/go/qits.wohlben.eu/x/-/v0.9.0", env.Idp.Agent(t), "")
		wantJSON(t, "a version without a hash", res, body, `{"ecosystem":"go","name":"qits.wohlben.eu/x","version":"v0.9.0","contentHash":null}`)
		res, body = env.Request(t, "GET", javaBase+"/go/absent/-/newest", env.Idp.Agent(t), "")
		wantText(t, "absent", res, body, 404, "no version of go absent is published")
	})
}
