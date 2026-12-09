package releaseorigin_test

import (
	"context"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/releaseorigin"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const route = "/artifacts/api/release-origins"

func start(t *testing.T, java http.Handler) *testkit.Env {
	return testkit.Start(t, testkit.Options{Families: []app.Family{releaseorigin.Family()}, Java: java})
}

func ptr(s string) *string { return &s }

func at(s string) time.Time {
	v, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		panic(err)
	}
	return v
}

// seed stores one row with the given recorded_at. "" is a null column.
func seed(t *testing.T, env *testkit.Env, typ, name, version, request, repository, recordedAt string) {
	t.Helper()
	p := store.ReleaseOriginCopyParams{PackageType: typ, PackageName: name, Version: version,
		RecordedAt: pgtype.Timestamptz{Time: at(recordedAt), Valid: true}}
	if request != "" {
		p.ReleaseRequestQualifiedID = &request
	}
	if repository != "" {
		p.RepositoryName = &repository
	}
	if err := env.Deps.Queries().ReleaseOriginCopy(context.Background(), p); err != nil {
		t.Fatal(err)
	}
}

func query(pairs ...string) string {
	q := url.Values{}
	for i := 0; i < len(pairs); i += 2 {
		q.Set(pairs[i], pairs[i+1])
	}
	return route + "?" + q.Encode()
}

// get asks as an agent and checks the status and the whole body.
func get(t *testing.T, env *testkit.Env, path string, status int, want string) {
	t.Helper()
	res, body := env.Request(t, "GET", path, env.Idp.Agent(t), "")
	if res.StatusCode != status || body != want {
		t.Errorf("GET %s = %d %s\nwant %d %s", path, res.StatusCode, body, status, want)
	}
	if got := res.Header.Get("Content-Type"); got != "application/json;charset=UTF-8" {
		t.Errorf("GET %s: Content-Type = %q", path, got)
	}
}

func TestMissingParametersAre400(t *testing.T) {
	env := start(t, nil)
	const want = `{"message":"packageType and packageName are required"}`
	for _, path := range []string{
		route,
		query("packageType", "docker"),
		query("packageName", "qits/x"),
		query("packageType", " \t", "packageName", "qits/x"),
		query("packageType", "docker", "packageName", "  "),
		query("packageType", "", "packageName", "", "version", "1"),
	} {
		get(t, env, path, 400, want)
	}
}

func TestNothingRecordedIsAnEmptyList(t *testing.T) {
	env := start(t, nil)
	get(t, env, query("packageType", "docker", "packageName", "qits/none"), 200, `{"origins":[]}`)
	get(t, env, query("packageType", "docker", "packageName", "qits/none", "version", "1"), 200, `{"origins":[]}`)
}

// The body of the Java service's golden master
// (a-release-origin-recorded-for-a-version), compact: key order, a null
// column, the instant without a fraction.
func TestBodyIsTheJavaBody(t *testing.T) {
	env := start(t, nil)
	seed(t, env, "docker", "qits/qits-contract-origin", "2026.1206.120000",
		"qits-contract-origin-service-rr-12", "qits-contract-origin-service", "2026-01-01T00:00:00Z")
	seed(t, env, "docker", "qits/qits-contract-origin", "2026.1205.120000",
		"", "qits-contract-origin-service", "2026-01-01T00:00:00Z")
	get(t, env, query("packageType", "docker", "packageName", "qits/qits-contract-origin"), 200,
		`{"origins":[{"packageType":"docker","packageName":"qits/qits-contract-origin","version":"2026.1206.120000",`+
			`"releaseRequestQualifiedId":"qits-contract-origin-service-rr-12","repositoryName":"qits-contract-origin-service",`+
			`"recordedAt":"2026-01-01T00:00:00Z"},`+
			`{"packageType":"docker","packageName":"qits/qits-contract-origin","version":"2026.1205.120000",`+
			`"releaseRequestQualifiedId":null,"repositoryName":"qits-contract-origin-service",`+
			`"recordedAt":"2026-01-01T00:00:00Z"}]}`)
}

func TestOrderNullsAndInstants(t *testing.T) {
	env := start(t, nil)
	// The newest recording first; the same instant: the higher version first.
	seed(t, env, "maven", "eu.wohlben.qits:lib<&>", "1.0", "lib-rr-1", "", "2026-03-01T10:00:00.5Z")
	seed(t, env, "maven", "eu.wohlben.qits:lib<&>", "3.0", "", "lib", "2026-02-01T10:00:00.123456Z")
	seed(t, env, "maven", "eu.wohlben.qits:lib<&>", "2.0", "lib-rr-2", "lib", "2026-02-01T10:00:00.123456Z")
	// Other packages and types do not show.
	seed(t, env, "maven", "eu.wohlben.qits:other", "9.0", "x-rr-1", "", "2026-04-01T00:00:00Z")
	seed(t, env, "npm", "eu.wohlben.qits:lib<&>", "9.0", "x-rr-1", "", "2026-04-01T00:00:00Z")
	one := `{"packageType":"maven","packageName":"eu.wohlben.qits:lib<&>","version":"1.0","releaseRequestQualifiedId":"lib-rr-1","repositoryName":null,"recordedAt":"2026-03-01T10:00:00.500Z"}`
	three := `{"packageType":"maven","packageName":"eu.wohlben.qits:lib<&>","version":"3.0","releaseRequestQualifiedId":null,"repositoryName":"lib","recordedAt":"2026-02-01T10:00:00.123456Z"}`
	two := `{"packageType":"maven","packageName":"eu.wohlben.qits:lib<&>","version":"2.0","releaseRequestQualifiedId":"lib-rr-2","repositoryName":"lib","recordedAt":"2026-02-01T10:00:00.123456Z"}`
	get(t, env, query("packageType", "maven", "packageName", "eu.wohlben.qits:lib<&>"), 200,
		`{"origins":[`+one+`,`+three+`,`+two+`]}`)

	// The type in any case, every value trimmed.
	get(t, env, query("packageType", " MaVeN ", "packageName", "\teu.wohlben.qits:lib<&> "), 200,
		`{"origins":[`+one+`,`+three+`,`+two+`]}`)
	// The name is matched exactly: another case is another package.
	get(t, env, query("packageType", "maven", "packageName", "EU.wohlben.qits:lib<&>"), 200, `{"origins":[]}`)

	// One version, trimmed; an unknown one; a blank one is no filter.
	get(t, env, query("packageType", "maven", "packageName", "eu.wohlben.qits:lib<&>", "version", " 2.0 "), 200, `{"origins":[`+two+`]}`)
	get(t, env, query("packageType", "maven", "packageName", "eu.wohlben.qits:lib<&>", "version", "7"), 200, `{"origins":[]}`)
	get(t, env, query("packageType", "maven", "packageName", "eu.wohlben.qits:lib<&>", "version", "  "), 200,
		`{"origins":[`+one+`,`+three+`,`+two+`]}`)
}

func TestRoles(t *testing.T) {
	env := start(t, nil)
	path := query("packageType", "docker", "packageName", "qits/x")
	for name, c := range map[string]struct {
		bearer string
		want   int
	}{
		"admin":        {env.Idp.Admin(t), 200},
		"agent":        {env.Idp.Agent(t), 200},
		"system":       {env.Idp.System(t), 200},
		"ci run":       {env.Idp.CIRun(t), 200},
		"another role": {env.Idp.Mint(t, []string{"qits:user"}, nil), 403},
		"no role":      {env.Idp.Mint(t, nil, nil), 403},
		"no token":     {"", 401},
	} {
		if res, body := env.Request(t, "GET", path, c.bearer, ""); res.StatusCode != c.want {
			t.Errorf("%s: %d %s, want %d", name, res.StatusCode, body, c.want)
		}
	}
	// The role check comes before the parameter check, as in the Java service.
	if res, _ := env.Request(t, "GET", route, env.Idp.Mint(t, []string{"qits:user"}, nil), ""); res.StatusCode != 403 {
		t.Errorf("a wrong role without parameters: %d, want 403", res.StatusCode)
	}
	if res, _ := env.Request(t, "POST", path, env.Idp.Admin(t), ""); res.StatusCode != 405 {
		t.Errorf("POST: %d, want 405", res.StatusCode)
	}
}

// --- the copy from the Java service ---

// fakeJava is the Java service's release-origins API.
type fakeJava struct {
	t      *testing.T
	calls  atomic.Int32
	status atomic.Int32 // 0 is 200

	mu     sync.Mutex
	bodies map[string]string // by version; "" is the whole list
	asked  []url.Values
	auth   []string
}

func (f *fakeJava) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet || r.URL.Path != route {
		f.t.Errorf("the Java service got %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
		return
	}
	f.calls.Add(1)
	f.mu.Lock()
	f.asked = append(f.asked, r.URL.Query())
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	body, ok := f.bodies[r.URL.Query().Get("version")]
	f.mu.Unlock()
	if s := int(f.status.Load()); s != 0 {
		w.WriteHeader(s)
		return
	}
	if !ok {
		body = `{"origins":[]}`
	}
	w.Header().Set("Content-Type", "application/json;charset=UTF-8")
	w.Write([]byte(body))
}

const (
	javaNew = `{"packageType":"docker","packageName":"qits/app","version":"2","releaseRequestQualifiedId":"app-rr-2","repositoryName":"app","recordedAt":"2026-02-02T02:02:02.250Z"}`
	javaOld = `{"packageType":"docker","packageName":"qits/app","version":"1","releaseRequestQualifiedId":null,"repositoryName":"app","recordedAt":"2026-01-01T01:01:01Z"}`
)

func TestMissWithVersionAsksJavaOnce(t *testing.T) {
	java := &fakeJava{t: t, bodies: map[string]string{"2": `{"origins":[` + javaNew + `]}`}}
	env := start(t, java)
	path := query("packageType", " Docker", "packageName", "qits/app", "version", "2")
	get(t, env, path, 200, `{"origins":[`+javaNew+`]}`)
	if java.calls.Load() != 1 {
		t.Fatalf("the Java service was asked %d times, want 1", java.calls.Load())
	}
	// The Java service got the normalised question and the service's own bearer.
	asked := java.asked[0]
	if asked.Get("packageType") != "docker" || asked.Get("packageName") != "qits/app" || asked.Get("version") != "2" {
		t.Errorf("the Java service was asked %v", asked)
	}
	if java.auth[0] != "Bearer "+env.Idp.Own(t) {
		t.Errorf("Authorization upstream = %q", java.auth[0])
	}
	// The row is local now: the second read does not ask.
	get(t, env, path, 200, `{"origins":[`+javaNew+`]}`)
	if java.calls.Load() != 1 {
		t.Errorf("the second read asked the Java service (%d calls)", java.calls.Load())
	}
	// A version that Java does not have either: asked, empty, nothing stored.
	get(t, env, query("packageType", "docker", "packageName", "qits/app", "version", "9"), 200, `{"origins":[]}`)
	if java.calls.Load() != 2 {
		t.Errorf("a miss asked the Java service %d times in all, want 2", java.calls.Load())
	}
}

func TestListMergesJavaRows(t *testing.T) {
	java := &fakeJava{t: t, bodies: map[string]string{"": `{"origins":[` + javaNew + `,` + javaOld + `]}`}}
	env := start(t, java)
	// Local rows: version 1 recorded later by the replay and with another
	// repository name, no request id; version 3 only here.
	seed(t, env, "docker", "qits/app", "1", "", "app-local", "2026-06-01T00:00:00Z")
	seed(t, env, "docker", "qits/app", "3", "app-rr-3", "", "2026-06-02T00:00:00Z")

	get(t, env, query("packageType", "docker", "packageName", "qits/app"), 200, `{"origins":[`+
		`{"packageType":"docker","packageName":"qits/app","version":"3","releaseRequestQualifiedId":"app-rr-3","repositoryName":null,"recordedAt":"2026-06-02T00:00:00Z"},`+
		javaNew+`,`+
		// The local value stays; recordedAt is Java's older one.
		`{"packageType":"docker","packageName":"qits/app","version":"1","releaseRequestQualifiedId":null,"repositoryName":"app-local","recordedAt":"2026-01-01T01:01:01Z"}]}`)
	if java.calls.Load() != 1 {
		t.Errorf("the Java service was asked %d times, want 1", java.calls.Load())
	}
	// A null column is filled from Java, and a newer Java time changes nothing.
	java.mu.Lock()
	java.bodies[""] = `{"origins":[{"packageType":"docker","packageName":"qits/app","version":"3","releaseRequestQualifiedId":"other-rr-9","repositoryName":"app","recordedAt":"2026-09-09T00:00:00Z"},` +
		// Rows that do not answer the question, or name no origin, are not stored.
		`{"packageType":"npm","packageName":"qits/app","version":"1","releaseRequestQualifiedId":"x-rr-1","repositoryName":null,"recordedAt":"2026-01-01T00:00:00Z"},` +
		`{"packageType":"docker","packageName":"qits/app","version":"8","releaseRequestQualifiedId":null,"repositoryName":null,"recordedAt":"2026-01-01T00:00:00Z"}]}`
	java.mu.Unlock()
	get(t, env, query("packageType", "docker", "packageName", "qits/app", "version", "3"), 200, `{"origins":[`+
		`{"packageType":"docker","packageName":"qits/app","version":"3","releaseRequestQualifiedId":"app-rr-3","repositoryName":null,"recordedAt":"2026-06-02T00:00:00Z"}]}`)
	if java.calls.Load() != 1 {
		t.Errorf("a version that is local asked the Java service")
	}
	get(t, env, query("packageType", "docker", "packageName", "qits/app", "version", ""), 200, `{"origins":[`+
		`{"packageType":"docker","packageName":"qits/app","version":"3","releaseRequestQualifiedId":"app-rr-3","repositoryName":"app","recordedAt":"2026-06-02T00:00:00Z"},`+
		javaNew+`,`+
		`{"packageType":"docker","packageName":"qits/app","version":"1","releaseRequestQualifiedId":null,"repositoryName":"app-local","recordedAt":"2026-01-01T01:01:01Z"}]}`)
	var n int
	if err := env.Pool.QueryRow(context.Background(), `select count(*) from release_origin`).Scan(&n); err != nil || n != 3 {
		t.Errorf("%d rows, %v; want 3", n, err)
	}
}

func TestJavaDownAnswersLocalRows(t *testing.T) {
	java := &fakeJava{t: t}
	env := start(t, java)
	seed(t, env, "docker", "qits/app", "1", "", "app", "2026-06-01T00:00:00Z")
	local := `{"origins":[{"packageType":"docker","packageName":"qits/app","version":"1","releaseRequestQualifiedId":null,"repositoryName":"app","recordedAt":"2026-06-01T00:00:00Z"}]}`
	for _, status := range []int{500, 503, 404, 401, 204} {
		java.status.Store(int32(status))
		get(t, env, query("packageType", "docker", "packageName", "qits/app"), 200, local)
		get(t, env, query("packageType", "docker", "packageName", "qits/app", "version", "2"), 200, `{"origins":[]}`)
	}
	// A body that is not the list.
	java.status.Store(0)
	java.mu.Lock()
	java.bodies = map[string]string{"": `<html>`, "2": `{"origins":"none"}`}
	java.mu.Unlock()
	get(t, env, query("packageType", "docker", "packageName", "qits/app"), 200, local)
	get(t, env, query("packageType", "docker", "packageName", "qits/app", "version", "2"), 200, `{"origins":[]}`)
	if java.calls.Load() != 12 {
		t.Errorf("the Java service was asked %d times, want 12", java.calls.Load())
	}
}

// The Java service does not listen at all.
func TestJavaUnreachableAnswersLocalRows(t *testing.T) {
	env := start(t, http.NotFoundHandler())
	seed(t, env, "docker", "qits/app", "1", "app-rr-1", "", "2026-06-01T00:00:00Z")
	was := env.Deps.Upstream
	env.Deps.Upstream = &upstream.Client{Origin: "http://127.0.0.1:1", Store: was.Store, Log: was.Log, Tokens: was.Tokens}
	get(t, env, query("packageType", "docker", "packageName", "qits/app"), 200,
		`{"origins":[{"packageType":"docker","packageName":"qits/app","version":"1","releaseRequestQualifiedId":"app-rr-1","repositoryName":null,"recordedAt":"2026-06-01T00:00:00Z"}]}`)
}
