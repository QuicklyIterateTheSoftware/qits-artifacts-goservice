package daemons

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/config"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
)

func TestMain(m *testing.M) { testkit.Main(m) }

func start(t *testing.T, java http.Handler, cfg func(*config.Config)) *testkit.Env {
	t.Helper()
	return testkit.Start(t, testkit.Options{Families: []app.Family{repositories.Family(), Family()}, Java: java, Config: cfg})
}

// send makes one request; chunked sends the body without a declared length.
func send(t *testing.T, env *testkit.Env, method, path, bearer string, body []byte, chunked bool) (*http.Response, string) {
	t.Helper()
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
		if chunked {
			r = io.MultiReader(r) // hides the length
		}
	}
	req, err := http.NewRequest(method, env.URL+path, r)
	if err != nil {
		t.Fatal(err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	return env.Do(t, req)
}

func sha(b string) string {
	sum := sha256.Sum256([]byte(b))
	return hex.EncodeToString(sum[:])
}

var instant = regexp.MustCompile(`"\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?Z"`)

// frozen renders a compact JSON answer as the golden masters are written:
// instants frozen, two-space indent, a final newline.
func frozen(t *testing.T, compact string) string {
	t.Helper()
	var out bytes.Buffer
	if err := json.Indent(&out, instant.ReplaceAll([]byte(compact), []byte(`"2026-01-01T00:00:00Z"`)), "", "  "); err != nil {
		t.Fatalf("not JSON: %q: %v", compact, err)
	}
	return out.String() + "\n"
}

type goldenIndex struct {
	States []struct {
		Slug       string            `json:"slug"`
		Params     map[string]string `json:"params"`
		Operations []struct {
			OperationID     string            `json:"operationId"`
			Method          string            `json:"method"`
			Path            string            `json:"path"`
			Body            json.RawMessage   `json:"body"`
			Status          int               `json:"status"`
			File            string            `json:"file"`
			ResponseHeaders map[string]string `json:"responseHeaders"`
		} `json:"operations"`
	} `json:"states"`
}

// The Java service's golden masters for this wire, replayed: the recorded
// request, then status, recorded headers and the answer file byte for byte.
func TestGoldenMasters(t *testing.T) {
	raw, err := os.ReadFile("testdata/index.json")
	if err != nil {
		t.Fatal(err)
	}
	var index goldenIndex
	if err := json.Unmarshal(raw, &index); err != nil {
		t.Fatal(err)
	}
	// What each state holds before the calls (ProviderStates of the Java tests).
	seeds := map[string][][3]string{
		"a-daemon-nothing-has-published":     nil,
		"a-daemon-with-two-versions":         {{"contract-daemon", "2026.1.0", "contract-daemon 2026.1.0"}, {"contract-daemon", "2026.2.0", "contract-daemon 2026.2.0"}},
		"the-qits-cli-published-as-a-daemon": {{"qits-platform-access-cli", "2100.1.0", "qits-platform-access-cli 2100.1.0\n"}},
	}
	operations := 0
	for _, state := range index.States {
		seed, known := seeds[state.Slug]
		if !known {
			t.Errorf("no seed for state %s", state.Slug)
			continue
		}
		for _, op := range state.Operations {
			operations++
			t.Run(state.Slug+"/"+op.OperationID, func(t *testing.T) {
				env := start(t, nil, nil)
				ci := env.Idp.CIRun(t)
				for _, s := range seed {
					if res, out := send(t, env, "PUT", Mount+"/"+s[0]+"/"+s[1], ci, []byte(s[2]), false); res.StatusCode != 201 {
						t.Fatalf("seed %v: %d %s", s, res.StatusCode, out)
					}
				}
				path := op.Path
				for k, v := range state.Params {
					path = strings.ReplaceAll(path, "{"+k+"}", v)
				}
				var body []byte
				if len(op.Body) > 0 {
					var text string
					if err := json.Unmarshal(op.Body, &text); err != nil {
						t.Fatal(err)
					}
					body = []byte(text)
				}
				res, out := send(t, env, op.Method, path, ci, body, false)
				if res.StatusCode != op.Status {
					t.Fatalf("%s %s: %d %s, want %d", op.Method, path, res.StatusCode, out, op.Status)
				}
				for name, want := range op.ResponseHeaders {
					if got := res.Header.Get(name); got != want {
						t.Errorf("header %s: %q, want %q", name, got, want)
					}
				}
				if op.File != "" {
					want, err := os.ReadFile(filepath.Join("testdata", op.File))
					if err != nil {
						t.Fatal(err)
					}
					if got := frozen(t, out); got != string(want) {
						t.Errorf("answer:\n%s\nwant:\n%s", got, want)
					}
				}
			})
		}
	}
	if operations != 7 {
		t.Errorf("replayed %d operations, the Java index has 7 for this wire", operations)
	}
}

func TestPublishAndRead(t *testing.T) {
	env := start(t, nil, func(c *config.Config) { c.Limits.Daemon = 64; c.Limits.Body = 1000 })
	ci, agent := env.Idp.CIRun(t), env.Idp.Agent(t)
	ctx := t.Context()
	binary := "#!/bin/sh\necho <daemon> & co\n"
	digest := sha(binary)

	// Who may publish: only a CI run. The refusal is plain text with a newline.
	for name, c := range map[string]struct {
		bearer string
		status int
		body   string
	}{
		"an agent":  {agent, 403, "only a CI run publishes; "},
		"an admin":  {env.Idp.Admin(t), 403, "only a CI run publishes; "},
		"a service": {env.Idp.System(t), 403, "only a CI run publishes; "},
	} {
		res, out := send(t, env, "PUT", Mount+"/qits-ci-daemon/1.0", c.bearer, []byte(binary), false)
		if res.StatusCode != c.status || !strings.HasPrefix(out, c.body) || !strings.HasSuffix(out, "\n") ||
			res.Header.Get("Content-Type") != "text/plain; charset=utf-8" || res.Header.Get("Www-Authenticate") != "" {
			t.Errorf("%s publishes: %d %q %v", name, res.StatusCode, out, res.Header)
		}
	}
	if res, _ := send(t, env, "PUT", Mount+"/qits-ci-daemon/1.0", "", []byte(binary), false); res.StatusCode != 401 {
		t.Errorf("a publish without a token: %d", res.StatusCode)
	}
	if n, _ := Names(ctx, env.Pool, Repository); len(n) != 0 {
		t.Fatalf("a refused publish stored something: %v", n)
	}

	// The publish and its receipt.
	res, out := send(t, env, "PUT", Mount+"/qits-ci-daemon/1.0", ci, []byte(binary), false)
	if res.StatusCode != 201 || res.Header.Get("Content-Type") != "application/json; charset=utf-8" {
		t.Fatalf("publish: %d %s %v", res.StatusCode, out, res.Header)
	}
	wantReceipt := `{"name":"qits-ci-daemon","version":"1.0","digest":"sha256:` + digest + `","sizeBytes":29,"publishedAt":"T"}`
	if got := instant.ReplaceAllString(out, `"T"`); got != wantReceipt {
		t.Errorf("receipt: %s\nwant:    %s", got, wantReceipt)
	}
	// The bytes are a file at a path a person can find.
	onDisk, err := os.ReadFile(filepath.Join(env.Data, "daemons", "daemons", "qits-ci-daemon", "1.0"))
	if err != nil || string(onDisk) != binary {
		t.Errorf("the file on the volume: %q %v", onDisk, err)
	}
	row, err := env.Deps.Files.Get(ctx, "daemons/daemons/qits-ci-daemon/1.0")
	if err != nil || row.Sha256 != digest || *row.PublishedBy != "ci-run-1" || row.Source != files.SourcePublish {
		t.Errorf("the stored_file row: %+v %v", row, err)
	}

	// A version never changes: 409 for the same bytes and for other bytes.
	conflict := "version 1.0 of qits-ci-daemon is already published (sha256:" + digest + "); daemon versions are immutable — publish a new version"
	for _, again := range []string{binary, "other bytes"} {
		res, out := send(t, env, "PUT", Mount+"/qits-ci-daemon/1.0", ci, []byte(again), false)
		if res.StatusCode != 409 || out != conflict || res.Header.Get("Content-Type") != "text/plain; charset=utf-8" {
			t.Errorf("re-publish of %q: %d %q", again, res.StatusCode, out)
		}
	}

	// GET and HEAD.
	for _, method := range []string{"GET", "HEAD"} {
		res, out := send(t, env, method, Mount+"/qits-ci-daemon/1.0", agent, nil, false)
		wantBody := binary
		if method == "HEAD" {
			wantBody = ""
		}
		if res.StatusCode != 200 || out != wantBody {
			t.Errorf("%s: %d %q", method, res.StatusCode, out)
		}
		for name, want := range map[string]string{
			"Content-Type": "application/octet-stream", "Content-Length": "29", "ETag": `"` + digest + `"`,
			"Docker-Content-Digest": "sha256:" + digest, "Cache-Control": "public, max-age=31536000, immutable",
		} {
			if got := res.Header.Get(name); got != want {
				t.Errorf("%s header %s: %q, want %q", method, name, got, want)
			}
		}
	}
	// A read moves accessed_at; a second read within the hour does not.
	first, _, _ := Find(ctx, env.Pool, Repository, "qits-ci-daemon", "1.0")
	if first.AccessedAt == nil {
		t.Fatal("a read did not set accessed_at")
	}
	send(t, env, "HEAD", Mount+"/qits-ci-daemon/1.0", agent, nil, false)
	if second, _, _ := Find(ctx, env.Pool, Repository, "qits-ci-daemon", "1.0"); !second.AccessedAt.Equal(*first.AccessedAt) {
		t.Errorf("accessed_at moved twice within the hour: %v then %v", first.AccessedAt, second.AccessedAt)
	}

	// Every refusal, with its exact sentence.
	for _, c := range []struct {
		name, method, path string
		body               []byte
		chunked            bool
		status             int
		want               string
	}{
		{"an empty body", "PUT", "/qits-ci-daemon/2.0", []byte{}, false, 400, "an empty body is not a daemon binary"},
		{"exactly the cap", "PUT", "/qits-ci-daemon/cap", bytes.Repeat([]byte("x"), 64), false, 201, ""},
		{"over the cap", "PUT", "/qits-ci-daemon/2.0", bytes.Repeat([]byte("x"), 65), false, 413, "Upload exceeds the repository type's size cap of 64 bytes"},
		{"over the cap, chunked", "PUT", "/qits-ci-daemon/2.0", bytes.Repeat([]byte("x"), 65), true, 413, "Upload exceeds the repository type's size cap of 64 bytes"},
		{"over the global ceiling", "PUT", "/qits-ci-daemon/2.0", bytes.Repeat([]byte("x"), 1001), false, 413, ""},
		{"no such version", "GET", "/qits-ci-daemon/9.9", nil, false, 404, "no such daemon binary: qits-ci-daemon version 9.9"},
		{"no such version, HEAD", "HEAD", "/qits-ci-daemon/9.9", nil, false, 404, ""},
		{"DELETE", "DELETE", "/qits-ci-daemon/1.0", nil, false, 405, "this daemon repository does not implement delete"},
		{"DELETE of anything", "DELETE", "/x/y/z", nil, false, 405, "this daemon repository does not implement delete"},
		{"no list route", "GET", "/qits-ci-daemon", nil, false, 404, "not a route this daemon repository serves: /artifacts/daemons/qits-ci-daemon"},
		{"the bare mount", "GET", "", nil, false, 404, "not a route this daemon repository serves: /artifacts/daemons"},
		{"no latest alias", "GET", "/qits-ci-daemon/latest", nil, false, 404, "no such daemon binary: qits-ci-daemon version latest"},
		{"no os/arch segment", "GET", "/qits-ci-daemon/1.0/linux", nil, false, 404, "not a route this daemon repository serves: /artifacts/daemons/qits-ci-daemon/1.0/linux"},
		{"an upper-case name", "GET", "/Qits/1.0", nil, false, 404, "not a route this daemon repository serves: /artifacts/daemons/Qits/1.0"},
		{"an encoded name", "GET", "/qits%2dci/1.0", nil, false, 404, "not a route this daemon repository serves: /artifacts/daemons/qits%2dci/1.0"},
		// The gate refuses a dot segment behind an escaped slash before any route.
		{"a traversal", "GET", "/qits/..%2f..", nil, false, 400, "The path holds a dot segment or an escaped slash.\n"},
		{"a dot version", "GET", "/qits/.hidden", nil, false, 404, "not a route this daemon repository serves: /artifacts/daemons/qits/.hidden"},
		{"POST", "POST", "/qits-ci-daemon/1.0", []byte("x"), false, 404, "not a route this daemon repository serves: /artifacts/daemons/qits-ci-daemon/1.0"},
		{"a 64-hex version", "GET", "/qits-ci-daemon/" + strings.Repeat("a", 64), nil, false, 404, "no such daemon binary: qits-ci-daemon version " + strings.Repeat("a", 64)},
	} {
		bearer := agent
		if c.method == "PUT" {
			bearer = ci
		}
		res, out := send(t, env, c.method, Mount+c.path, bearer, c.body, c.chunked)
		if res.StatusCode != c.status || (c.status != 201 && out != c.want) {
			t.Errorf("%s: %d %q, want %d %q", c.name, res.StatusCode, out, c.status, c.want)
		}
		if c.status >= 400 && c.want != "" && !strings.HasPrefix(res.Header.Get("Content-Type"), "text/plain") {
			t.Errorf("%s: Content-Type %q", c.name, res.Header.Get("Content-Type"))
		}
	}
	if _, ok, _ := Find(ctx, env.Pool, Repository, "qits-ci-daemon", "2.0"); ok {
		t.Error("a refused publish left a row")
	}
	if left, _ := os.ReadDir(filepath.Join(env.Data, ".tmp")); len(left) != 0 {
		t.Errorf("temp files left: %v", left)
	}

	// The Go API for the GC and the explorer.
	send(t, env, "PUT", Mount+"/another/1.0", ci, []byte(binary), false) // the same bytes under another name
	all, err := List(ctx, env.Pool, Repository)
	if err != nil || len(all) != 3 || all[0].Name != "another" || all[0].StoredAt.IsZero() || all[0].Source != "publish" || all[0].Path != "daemons/daemons/another/1.0" {
		t.Errorf("List: %+v %v", all, err)
	}
	if names, _ := Names(ctx, env.Pool, Repository); strings.Join(names, ",") != "another,qits-ci-daemon" {
		t.Errorf("Names: %v", names)
	}
	versions, _ := Versions(ctx, env.Pool, Repository, "qits-ci-daemon")
	if len(versions) != 2 || versions[0].Version != "cap" || versions[1].Version != "1.0" {
		t.Errorf("Versions, newest first: %+v", versions)
	}
	// The repository list counts versions, and the bytes of distinct contents.
	if items, size, err := env.Deps.CounterOf("DAEMON_BINARIES")(ctx, Repository); err != nil || items != 3 || size != 29+64 {
		t.Errorf("counter: %d items, %d bytes, %v", items, size, err)
	}
	if ok, err := Delete(ctx, env.Deps, Repository, "qits-ci-daemon", "1.0"); !ok || err != nil {
		t.Fatalf("Delete: %v %v", ok, err)
	}
	if ok, _ := Delete(ctx, env.Deps, Repository, "qits-ci-daemon", "1.0"); ok {
		t.Error("Delete of a version that is gone says it was there")
	}
	if has, _ := Has(ctx, env.Pool, Repository, "qits-ci-daemon", "1.0"); has {
		t.Error("the row is still there after Delete")
	}
	if _, err := env.Deps.Files.Get(ctx, "daemons/daemons/qits-ci-daemon/1.0"); err != files.ErrNotFound {
		t.Errorf("the stored_file row after Delete: %v", err)
	}
	if _, err := os.Stat(filepath.Join(env.Data, "daemons", "daemons", "qits-ci-daemon", "1.0")); !os.IsNotExist(err) {
		t.Errorf("the file after Delete: %v", err)
	}
	// No tombstone: a collected version may be published again.
	if res, out := send(t, env, "PUT", Mount+"/qits-ci-daemon/1.0", ci, []byte("new bytes"), false); res.StatusCode != 201 {
		t.Errorf("re-publish after Delete: %d %s", res.StatusCode, out)
	}
}

// Without the repository row every route answers the Java service's 404.
func TestRepositoryRowMissing(t *testing.T) {
	env := testkit.Start(t, testkit.Options{Families: []app.Family{Family()}})
	want := `no such daemon repository 'daemons'; create it with PUT /artifacts/api/repositories/daemons {"type":"daemon-binaries"}`
	if res, out := send(t, env, "GET", Mount+"/a/1.0", env.Idp.Agent(t), nil, false); res.StatusCode != 404 || out != want {
		t.Errorf("GET: %d %q", res.StatusCode, out)
	}
	if res, out := send(t, env, "PUT", Mount+"/a/1.0", env.Idp.CIRun(t), []byte("x"), false); res.StatusCode != 404 || out != want {
		t.Errorf("PUT: %d %q", res.StatusCode, out)
	}
}

// Many publishers of one version at once: one wins, the others get the 409
// that names the winner's digest, and the file is the winner's.
func TestTwoWritersOverHTTP(t *testing.T) {
	env := start(t, nil, nil)
	ci := env.Idp.CIRun(t)
	const writers = 8
	var wg sync.WaitGroup
	statuses, bodies := make([]int, writers), make([]string, writers)
	for i := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, out := send(t, env, "PUT", Mount+"/racer/1.0", ci, []byte(strings.Repeat("x", i+1)), false)
			statuses[i], bodies[i] = res.StatusCode, out
		}()
	}
	wg.Wait()
	e, ok, err := Find(t.Context(), env.Pool, Repository, "racer", "1.0")
	if err != nil || !ok {
		t.Fatalf("no row after the race: %v", err)
	}
	created := 0
	for i, s := range statuses {
		switch s {
		case 201:
			created++
			if !strings.Contains(bodies[i], e.SHA256) {
				t.Errorf("the winner's receipt %s does not name the stored digest %s", bodies[i], e.SHA256)
			}
		case 409:
			if !strings.Contains(bodies[i], "(sha256:"+e.SHA256+")") {
				t.Errorf("a loser's 409 does not name the winner: %s", bodies[i])
			}
		default:
			t.Errorf("writer %d: %d %s", i, s, bodies[i])
		}
	}
	if created != 1 {
		t.Errorf("%d writers won, want 1: %v", created, statuses)
	}
	_, out := send(t, env, "GET", Mount+"/racer/1.0", ci, nil, false)
	if sha(out) != e.SHA256 || int64(len(out)) != e.SizeBytes {
		t.Errorf("the served bytes are not the row's: %d bytes", len(out))
	}
}

// Two processes on one volume and one database (a deploy): each has its own
// view of the volume. Both store the same version at once.
func TestTwoProcesses(t *testing.T) {
	env := start(t, nil, nil)
	ctx := t.Context()
	otherVolume, err := blobfs.Open(env.Data)
	if err != nil {
		t.Fatal(err)
	}
	other := *env.Deps
	other.Volume, other.Files = otherVolume, &files.Files{Volume: otherVolume, DB: env.Pool}
	views := []*handler{{env.Deps}, {&other}}
	for round := range 20 {
		version := "1." + string(rune('a'+round))
		outcomes := make([]files.Outcome, 2)
		errs := make([]error, 2)
		var wg sync.WaitGroup
		for i, h := range views {
			wg.Add(1)
			go func() {
				defer wg.Done()
				temp, err := h.d.Volume.Stage(ctx, strings.NewReader(strings.Repeat("b", i+1)), blobfs.WriteOptions{})
				if err != nil {
					errs[i] = err
					return
				}
				outcomes[i], _, errs[i] = storeBinary(ctx, h.d, temp, "twin", version, time.Now(), files.SourcePublish, "ci")
			}()
		}
		wg.Wait()
		if errs[0] != nil || errs[1] != nil {
			t.Fatalf("round %d: %v %v", round, errs[0], errs[1])
		}
		if (outcomes[0] == files.Created) == (outcomes[1] == files.Created) {
			t.Fatalf("round %d: outcomes %v, want exactly one Created", round, outcomes)
		}
		e, ok, _ := Find(ctx, env.Pool, Repository, "twin", version)
		onDisk, err := os.ReadFile(filepath.Join(env.Data, "daemons", "daemons", "twin", version))
		if !ok || err != nil || sha(string(onDisk)) != e.SHA256 {
			t.Fatalf("round %d: the file does not match the row: %+v %q %v", round, e, onDisk, err)
		}
	}
	if left, _ := os.ReadDir(filepath.Join(env.Data, ".tmp")); len(left) != 0 {
		t.Errorf("temp files left: %v", left)
	}
}

// java is a Java service that holds one daemon binary.
type java struct {
	gets, heads, lists atomic.Int32
	// mode: "" serves; "down" answers 500; "short" sends less than it declares.
	mode atomic.Value
	// explorer is the status of the explorer listing; 0 serves it.
	explorer atomic.Int32
}

const (
	javaBinary      = "the binary of the java store\n"
	javaPublishedAt = "2026-03-04T05:06:07.123456Z"
)

func (j *java) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	mode, _ := j.mode.Load().(string)
	if mode == "down" {
		http.Error(w, "boom", 500)
		return
	}
	switch r.URL.Path {
	case Mount + "/old/1.0":
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("ETag", `"`+sha(javaBinary)+`"`)
		w.Header().Set("Docker-Content-Digest", "sha256:"+sha(javaBinary))
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		w.Header().Set("Content-Length", "29")
		if r.Method == http.MethodHead {
			j.heads.Add(1)
			return
		}
		j.gets.Add(1)
		if mode == "short" {
			_, _ = io.WriteString(w, "the bin")
			return
		}
		_, _ = io.WriteString(w, javaBinary)
	case "/artifacts/api/repositories/daemons/daemons/old/versions":
		j.lists.Add(1)
		if s := j.explorer.Load(); s != 0 {
			w.WriteHeader(int(s))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"versions":[{"version":"1.0","digest":"sha256:`+sha(javaBinary)+`","sizeBytes":29,"publishedAt":"`+javaPublishedAt+`","accessedAt":null}]}`)
	default:
		http.NotFound(w, r)
	}
}

// waitFor polls until the copy of a relayed binary is stored (the row is
// written after the answer's last byte).
func waitFor(t *testing.T, env *testkit.Env, name, version string) (Entry, bool) {
	t.Helper()
	for range 200 {
		if e, ok, _ := Find(t.Context(), env.Pool, Repository, name, version); ok {
			return e, true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return Entry{}, false
}

func TestUpstream(t *testing.T) {
	old := &java{}
	env := start(t, old, nil)
	ci, agent := env.Idp.CIRun(t), env.Idp.Agent(t)
	ctx := t.Context()
	digest := sha(javaBinary)
	stored := func() bool {
		_, ok, _ := Find(ctx, env.Pool, Repository, "old", "1.0")
		return ok
	}

	// Absent here and there: the family's own 404.
	if res, out := send(t, env, "GET", Mount+"/none/1.0", agent, nil, false); res.StatusCode != 404 || out != "no such daemon binary: none version 1.0" {
		t.Errorf("absent everywhere: %d %q", res.StatusCode, out)
	}
	// The Java service is down: 502, never a 404, and a publish is refused.
	old.mode.Store("down")
	for _, method := range []string{"GET", "HEAD"} {
		if res, out := send(t, env, method, Mount+"/old/1.0", agent, nil, false); res.StatusCode != 502 || (method == "GET" && out != "the Java artifact service could not answer this request") {
			t.Errorf("%s with the Java service down: %d %q", method, res.StatusCode, out)
		}
	}
	if res, out := send(t, env, "PUT", Mount+"/old/1.0", ci, []byte("mine"), false); res.StatusCode != 502 || res.Header.Get("Content-Type") != "text/plain; charset=utf-8" {
		t.Errorf("a publish with the Java service down: %d %q", res.StatusCode, out)
	}
	if stored() {
		t.Fatal("a publish went through while the Java service could not tell")
	}
	// A broken body leaves nothing.
	old.mode.Store("short")
	send(t, env, "GET", Mount+"/old/1.0", agent, nil, false)
	time.Sleep(100 * time.Millisecond)
	if stored() {
		t.Fatal("a broken body was stored")
	}
	if left, _ := os.ReadDir(filepath.Join(env.Data, ".tmp")); len(left) != 0 {
		t.Errorf("temp files left after a broken body: %v", left)
	}
	old.mode.Store("")

	// HEAD of a Java-only version: the Java headers, nothing stored.
	res, _ := send(t, env, "HEAD", Mount+"/old/1.0", agent, nil, false)
	if res.StatusCode != 200 || res.Header.Get("Docker-Content-Digest") != "sha256:"+digest || res.Header.Get("Content-Length") != "29" || res.Header.Get(upstream.Header) != "java" {
		t.Errorf("HEAD of a Java-only version: %d %v", res.StatusCode, res.Header)
	}
	// A publish over a Java-only version: 409 with the Java digest.
	res, out := send(t, env, "PUT", Mount+"/old/1.0", ci, []byte("mine"), false)
	if res.StatusCode != 409 || out != "version 1.0 of old is already published (sha256:"+digest+"); daemon versions are immutable — publish a new version" {
		t.Errorf("a publish over a Java-only version: %d %q", res.StatusCode, out)
	}
	if stored() {
		t.Fatal("HEAD or a refused publish stored something")
	}

	// A reader whom the Java explorer refuses gets the bytes, but nothing
	// is stored: the publish time is not known.
	old.explorer.Store(403)
	res, out = send(t, env, "GET", Mount+"/old/1.0", agent, nil, false)
	if res.StatusCode != 200 || out != javaBinary {
		t.Fatalf("a read without the publish time: %d %q", res.StatusCode, out)
	}
	for old.lists.Load() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	if stored() {
		t.Fatal("a copy was stored without its publish time")
	}
	old.explorer.Store(0)

	// Miss, then copy: served from the Java service and stored.
	gets := old.gets.Load()
	res, out = send(t, env, "GET", Mount+"/old/1.0", agent, nil, false)
	if res.StatusCode != 200 || out != javaBinary || res.Header.Get(upstream.Header) != "java" || res.Header.Get("ETag") != `"`+digest+`"` {
		t.Fatalf("copy on read: %d %q %v", res.StatusCode, out, res.Header)
	}
	e, ok := waitFor(t, env, "old", "1.0")
	want, _ := time.Parse(time.RFC3339Nano, javaPublishedAt)
	if !ok || e.Source != "upstream" || e.SHA256 != digest || !e.PublishedAt.Equal(want) {
		t.Fatalf("the copied row: %+v (want published at %v)", e, want)
	}
	if row, err := env.Deps.Files.Get(ctx, e.Path); err != nil || row.Source != files.SourceUpstream || row.PublishedBy != nil {
		t.Errorf("the copied stored_file row: %+v %v", row, err)
	}
	// The second read is local.
	res, out = send(t, env, "GET", Mount+"/old/1.0", agent, nil, false)
	if res.StatusCode != 200 || out != javaBinary || res.Header.Get(upstream.Header) != "" || old.gets.Load() != gets+1 ||
		res.Header.Get("Docker-Content-Digest") != "sha256:"+digest {
		t.Errorf("the second read: %d %q %v (GETs %d)", res.StatusCode, out, res.Header, old.gets.Load()-gets)
	}
	// And the publish rule now answers from here.
	heads := old.heads.Load()
	if res, _ := send(t, env, "PUT", Mount+"/old/1.0", ci, []byte("mine"), false); res.StatusCode != 409 || old.heads.Load() != heads {
		t.Errorf("a publish over the copy: %d (asked the Java service %d times)", res.StatusCode, old.heads.Load()-heads)
	}
	// A new version is published here; the Java service is only asked.
	if res, out := send(t, env, "PUT", Mount+"/old/2.0", ci, []byte("new"), false); res.StatusCode != 201 {
		t.Errorf("a new version with the upstream on: %d %s", res.StatusCode, out)
	}
	// The newest by publish time is the new one, not the old copy.
	versions, _ := Versions(ctx, env.Pool, Repository, "old")
	if len(versions) != 2 || versions[0].Version != "2.0" {
		t.Errorf("the copy became the latest: %+v", versions)
	}
}
