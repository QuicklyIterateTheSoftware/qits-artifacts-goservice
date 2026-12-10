package releaseorigin_test

import (
	"context"
	"net/url"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/releaseorigin"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const route = "/artifacts/api/release-origins"

func start(t *testing.T) *testkit.Env {
	return testkit.Start(t, testkit.Options{Families: []app.Family{releaseorigin.Family()}})
}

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
	var req, repo *string
	if request != "" {
		req = &request
	}
	if repository != "" {
		repo = &repository
	}
	if _, err := env.Pool.Exec(context.Background(), `INSERT INTO release_origin (package_type, package_name, version,
		release_request_qualified_id, repository_name, recorded_at) VALUES ($1, $2, $3, $4, $5, $6)`,
		typ, name, version, req, repo, at(recordedAt)); err != nil {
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
	env := start(t)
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
	env := start(t)
	get(t, env, query("packageType", "docker", "packageName", "qits/none"), 200, `{"origins":[]}`)
	get(t, env, query("packageType", "docker", "packageName", "qits/none", "version", "1"), 200, `{"origins":[]}`)
}

// The body of the Java service's golden master
// (a-release-origin-recorded-for-a-version), compact: key order, a null
// column, the instant without a fraction.
func TestBodyIsTheJavaBody(t *testing.T) {
	env := start(t)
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
	env := start(t)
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
	env := start(t)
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
