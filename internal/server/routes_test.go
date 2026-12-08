package server_test

import (
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/families"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/server"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

func start(t *testing.T) *testkit.Env {
	return testkit.Start(t, testkit.Options{Families: families.All()})
}

type recorder struct {
	*http.ServeMux
	patterns []string
}

func (r *recorder) Handle(pattern string, h http.Handler) {
	r.patterns = append(r.patterns, pattern)
	r.ServeMux.Handle(pattern, h)
}

func (r *recorder) HandleFunc(pattern string, h func(http.ResponseWriter, *http.Request)) {
	r.Handle(pattern, http.HandlerFunc(h))
}

var pathParam = regexp.MustCompile(`\{[^}]*\}`)

// The API document is the Java service's. Every operation in it is routed,
// and every route registered with a method is an operation of the document,
// unless its family hides it as the Java service does. A pattern without a
// method ("/artifacts/maven/") is a mount its family routes itself.
// (The same check as contracts.CheckOpenAPI of qits-integrations-golib,
// which the contract tests will run; this one needs no pact library.)
func TestTheAPIDocumentAndTheRoutesAgree(t *testing.T) {
	env := start(t)
	raw, err := os.ReadFile("../../docs/openapi.yml")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Paths map[string]map[string]yaml.Node `yaml:"paths"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	rec := &recorder{ServeMux: http.NewServeMux()}
	env.Register(app.Documented(rec, server.Hidden(families.All())...))

	documented := map[string]bool{}
	operations := 0
	for path, verbs := range doc.Paths {
		for _, verb := range []string{"get", "put", "post", "delete", "patch", "head", "options"} {
			node, ok := verbs[verb]
			if !ok {
				continue
			}
			var op struct {
				OperationID string `yaml:"operationId"`
			}
			if err := node.Decode(&op); err != nil || op.OperationID == "" {
				t.Errorf("%s %s has no operationId", verb, path)
			}
			operations++
			method := strings.ToUpper(verb)
			documented[method+" "+pathParam.ReplaceAllString(path, "{}")] = true
			req := httptest.NewRequest(method, pathParam.ReplaceAllString(path, "x"), nil)
			if _, pattern := rec.Handler(req); pattern == "" {
				t.Errorf("the document has %s %s (%s), and no route serves it", method, path, op.OperationID)
			}
		}
	}
	if operations != 50 {
		t.Errorf("the document has %d operations; the Java service's has 50", operations)
	}
	sort.Strings(rec.patterns)
	for _, pattern := range rec.patterns {
		method, path, ok := strings.Cut(pattern, " ")
		if !ok {
			continue
		}
		if !documented[method+" "+pathParam.ReplaceAllString(path, "{}")] {
			t.Errorf("the route %s is not in docs/openapi.yml; document it, or hide it in the family (app.Family.Hidden)", pattern)
		}
	}
}

// Every route of the Java service that the notes list (java-surface.md),
// also those its API document leaves out, reaches a family: with a
// credential that may call it, the stub answers 501 (repositories is built:
// 200). When a family is built, its line moves to the family's own tests.
func TestEveryRouteOfTheJavaServiceIsRegistered(t *testing.T) {
	env := start(t)
	read, ci, system := env.Idp.Agent(t), env.Idp.CIRun(t), env.Idp.System(t)
	type route struct {
		method, path, bearer string
		want                 int
	}
	var routes []route
	add := func(bearer string, want int, lines ...string) {
		for _, l := range lines {
			method, path, _ := strings.Cut(l, " ")
			routes = append(routes, route{method, path, bearer, want})
		}
	}
	// Maven (Part 10): HEAD, GET, PUT on one regex; DELETE and the rest are the family's.
	add(read, 501, "GET /artifacts/maven/maven/org/example/lib/1.0/lib-1.0.jar", "HEAD /artifacts/maven/maven/org/example/lib/1.0/lib-1.0.pom",
		"GET /artifacts/maven/maven/org/example/lib/maven-metadata.xml", "GET /artifacts/maven/maven/org/example/lib/1.0/lib-1.0.jar.sha1",
		"DELETE /artifacts/maven/maven/org/example/lib/1.0/lib-1.0.jar", "GET /artifacts/maven", "POST /artifacts/maven/maven/x")
	add(ci, 501, "PUT /artifacts/maven/maven/org/example/lib/1.0/lib-1.0.jar")
	// npm (11.3).
	add(read, 501, "GET /artifacts/npm/npm/left-pad", "HEAD /artifacts/npm/npm/left-pad", "GET /artifacts/npm/npm/@scope%2fname", "GET /artifacts/npm/npm/@scope/name",
		"GET /artifacts/npm/npm/left-pad/-/left-pad-1.0.0.tgz", "HEAD /artifacts/npm/npm/left-pad/-/left-pad-1.0.0.tgz",
		"GET /artifacts/npm/npm/-/package/left-pad/dist-tags", "GET /artifacts/npm/npm/-/ping", "HEAD /artifacts/npm/npm/-/ping",
		"DELETE /artifacts/npm/npm/left-pad", "POST /artifacts/npm/npm/-/npm/v1/security/audits/quick", "GET /artifacts/npm/npm/-/v1/search", "GET /artifacts/npm")
	add(ci, 501, "PUT /artifacts/npm/npm/left-pad", "PUT /artifacts/npm/npm/@scope%2fname", "PUT /artifacts/npm/npm/-/package/left-pad/dist-tags/latest")
	// Go modules (Part 12).
	add(read, 501, "GET /artifacts/go/go/qits.wohlben.eu/x/@v/list", "GET /artifacts/go/go/qits.wohlben.eu/x/@v/v1.0.0.info", "GET /artifacts/go/go/qits.wohlben.eu/x/@v/v1.0.0.mod",
		"GET /artifacts/go/go/qits.wohlben.eu/x/@v/v1.0.0.zip", "HEAD /artifacts/go/go/qits.wohlben.eu/x/@v/v1.0.0.zip", "GET /artifacts/go/go/qits.wohlben.eu/x/@latest",
		"DELETE /artifacts/go/go/qits.wohlben.eu/x/@v/v1.0.0.zip", "GET /artifacts/go")
	add(ci, 501, "PUT /artifacts/go/go/qits.wohlben.eu/x/@v/v1.0.0.mod", "PUT /artifacts/go/go/qits.wohlben.eu/x/@v/v1.0.0.zip", "PUT /artifacts/go/go/qits.wohlben.eu/x/@v/v1.0.0.info")
	// OCI (13.4).
	add(read, 501, "GET /v2", "GET /v2/", "GET /v2/qits/app/blobs/sha256:"+strings.Repeat("a", 64), "HEAD /v2/qits/app/blobs/sha256:"+strings.Repeat("a", 64),
		"GET /v2/qits/app/blobs/uploads/session-1", "GET /v2/qits/app/manifests/latest", "HEAD /v2/qits/app/manifests/latest",
		"GET /v2/qits/app/tags/list", "DELETE /v2/qits/app/manifests/latest", "GET /v2/_catalog")
	add(ci, 501, "POST /v2/qits/app/blobs/uploads/", "PATCH /v2/qits/app/blobs/uploads/session-1", "PUT /v2/qits/app/blobs/uploads/session-1?digest=sha256:x", "PUT /v2/qits/app/manifests/latest")
	// Docs, SBOMs, daemons, content hashes (Part 15).
	add(read, 501, "GET /artifacts/docs/docs", "GET /artifacts/docs/docs/@userflows%2fqits-artifacts", "GET /artifacts/docs/docs/site/-/1.0", "GET /artifacts/docs/docs/site/-/1.0/index.html",
		"DELETE /artifacts/docs/docs/site/-/1.0",
		"GET /artifacts/sboms/npm/@qits%2fname", "GET /artifacts/sboms/docker/name/-/1.0", "HEAD /artifacts/sboms/docker/name/-/1.0",
		"GET /artifacts/daemons/qits-ci-daemon/1.0", "HEAD /artifacts/daemons/qits-ci-daemon/1.0",
		"GET /artifacts/content-hashes/maven/eu.wohlben.qits:lib/-/1.0", "HEAD /artifacts/content-hashes/maven/eu.wohlben.qits:lib/-/1.0", "GET /artifacts/content-hashes/npm/left-pad/-/newest")
	add(ci, 501, "PUT /artifacts/docs/docs/site/-/1.0", "PUT /artifacts/sboms/docker/name/-/1.0", "PUT /artifacts/daemons/qits-ci-daemon/1.0")
	// The explorer API (/artifacts/api; 14.1, 15.5, 15.6, Part 16, 17.5).
	add(read, 501, "GET /artifacts/api/repositories/ci-screenshots/blobs", "GET /artifacts/api/repositories/ci-screenshots/blobs/"+strings.Repeat("a", 64), "HEAD /artifacts/api/repositories/ci-screenshots/blobs/"+strings.Repeat("a", 64),
		"GET /artifacts/api/repositories/qits/images", "GET /artifacts/api/repositories/qits/images/app/tags", "GET /artifacts/api/repositories/qits/images/app/manifests",
		"GET /artifacts/api/repositories/npm/packages", "GET /artifacts/api/repositories/npm/packages/left-pad/versions",
		"GET /artifacts/api/repositories/maven/maven-packages", "GET /artifacts/api/repositories/maven/maven-packages/eu.wohlben.qits:lib/versions",
		"GET /artifacts/api/repositories/daemons/daemons", "GET /artifacts/api/repositories/daemons/daemons/qits-ci-daemon/versions",
		"GET /artifacts/api/repositories/docs/docs", "GET /artifacts/api/repositories/docs/docs/site/versions",
		"GET /artifacts/api/release-origins", "GET /artifacts/api/store/summary", "GET /artifacts/api/gc/plan", "GET /artifacts/api/gc/repositories")
	add(ci, 501, "POST /artifacts/api/repositories/ci-screenshots/blobs")
	add(system, 501, "POST /artifacts/api/gc/plan", "POST /artifacts/api/gc/repositories", "POST /artifacts/api/gc/sweep", "POST /artifacts/api/applications/qits-ci/purge",
		"GET /artifacts/q/swagger-ui", "GET /artifacts/q/swagger-ui/index.html")
	// Built already.
	add(read, 200, "GET /artifacts/api/repositories", "GET /artifacts/q/openapi", "GET /artifacts/q/openapi?format=json")
	add("", 200, "GET /artifacts/q/health", "GET /artifacts/q/health/live", "GET /artifacts/q/health/ready", "GET /artifacts/q/health/started")

	for _, r := range routes {
		var body string
		if r.method == "PUT" || r.method == "POST" || r.method == "PATCH" {
			body = "x"
		}
		res, out := env.Request(t, r.method, r.path, r.bearer, body)
		if res.StatusCode != r.want {
			t.Errorf("%s %s: %d %s, want %d", r.method, r.path, res.StatusCode, out, r.want)
		}
	}
	// The repositories PUT is built too.
	if res, out := env.Request(t, "PUT", "/artifacts/api/repositories/extra", system, `{"type":"docs"}`); res.StatusCode != 200 {
		t.Errorf("PUT repositories: %d %s", res.StatusCode, out)
	}
	// Nothing else is served: "/" and unknown paths are 404 behind the gate.
	for _, path := range []string{"/", "/artifacts", "/artifacts/api/nothing", "/artifacts/q/metrics"} {
		if res, _ := env.Request(t, "GET", path, read, ""); res.StatusCode != 404 {
			t.Errorf("GET %s: %d, want 404", path, res.StatusCode)
		}
	}
}

// Who may call the explorer API, as the Java service's tests have it
// (AdminWriteGuardTest, AgentReadAccessTest, MachineReadAccessTest). 501
// means "admitted": the stub behind the role check answered.
func TestRolesOfTheAPI(t *testing.T) {
	env := start(t)
	agent, admin, ci, system := env.Idp.Agent(t), env.Idp.Admin(t), env.Idp.CIRun(t), env.Idp.System(t)
	other := env.Idp.Mint(t, []string{"qits:git:external"}, nil)
	for _, c := range []struct {
		name, method, path, bearer string
		want                       int
	}{
		{"a CI run uploads a blob", "POST", "/artifacts/api/repositories/ci-screenshots/blobs", ci, 501},
		{"an agent may not upload", "POST", "/artifacts/api/repositories/ci-screenshots/blobs", agent, 403},
		{"an admin may not upload", "POST", "/artifacts/api/repositories/ci-screenshots/blobs", admin, 403},
		{"an upload without a token", "POST", "/artifacts/api/repositories/ci-screenshots/blobs", "", 401},
		{"an agent reads blobs", "GET", "/artifacts/api/repositories/ci-screenshots/blobs", agent, 501},
		{"another role reads nothing", "GET", "/artifacts/api/repositories/ci-screenshots/blobs", other, 403},
		{"another role reads no explorer route", "GET", "/artifacts/api/repositories/npm/packages", other, 403},
		{"an agent reads the store summary", "GET", "/artifacts/api/store/summary", agent, 501},
		{"an agent reads the plan", "GET", "/artifacts/api/gc/plan", agent, 501},
		{"an agent may not plan with pins", "POST", "/artifacts/api/gc/plan", agent, 403},
		{"an agent may not plan repositories", "POST", "/artifacts/api/gc/repositories", agent, 403},
		{"an agent may not sweep", "POST", "/artifacts/api/gc/sweep", agent, 403},
		{"an admin plans with pins", "POST", "/artifacts/api/gc/plan", admin, 501},
		{"an admin may not sweep", "POST", "/artifacts/api/gc/sweep", admin, 403},
		{"a service sweeps", "POST", "/artifacts/api/gc/sweep", system, 501},
		{"an admin may not purge", "POST", "/artifacts/api/applications/x/purge", admin, 403},
		{"a service purges", "POST", "/artifacts/api/applications/x/purge", system, 501},
		{"a release-origin read without a token", "GET", "/artifacts/api/release-origins", "", 401},
	} {
		res, out := env.Request(t, c.method, c.path, c.bearer, "")
		if res.StatusCode != c.want {
			t.Errorf("%s: %s %s answered %d %s, want %d", c.name, c.method, c.path, res.StatusCode, out, c.want)
		}
	}
}

// Every wire family that takes publishes has claimed its surface on the guard.
func TestEveryPublishSurfaceIsClaimed(t *testing.T) {
	env := start(t)
	got := map[string]string{}
	for _, s := range env.Deps.Guard.Surfaces() {
		got[s.Prefix] = strings.Join(s.Methods, ",")
	}
	want := map[string]string{
		"/v2/": "POST,PATCH,PUT", "/artifacts/npm/": "PUT", "/artifacts/maven/": "PUT", "/artifacts/daemons/": "PUT",
		"/artifacts/docs/": "PUT", "/artifacts/sboms/": "PUT", "/artifacts/go/": "PUT",
	}
	if len(got) != len(want) {
		t.Fatalf("surfaces: %v", got)
	}
	for prefix, methods := range want {
		if got[prefix] != methods {
			t.Errorf("surface %s: %q, want %q", prefix, got[prefix], methods)
		}
	}
}
