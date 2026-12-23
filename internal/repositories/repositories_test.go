package repositories_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/config"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

func start(t *testing.T, change func(*config.Config)) *testkit.Env {
	return testkit.Start(t, testkit.Options{Families: []app.Family{repositories.Family()}, Config: change})
}

// The eighteen repositories (eleven hosted and seven pull-through caches) are made at start, and a second run adds nothing.
func TestSeedsAtStart(t *testing.T) {
	env := start(t, nil)
	ctx := context.Background()
	rows, err := env.Deps.Queries().ListRepositories(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, r := range rows {
		got[r.Name] = r.Type
	}
	want := map[string]string{
		"ci-screenshots": "CI_SCREENSHOTS", "ci-videos": "CI_VIDEOS", "ci-baselines": "CI_BASELINES",
		"qits": "OCI_IMAGES", "npm": "NPM_PACKAGES", "maven": "MAVEN_PACKAGES", "daemons": "DAEMON_BINARIES",
		"docs": "DOCS", "sboms": "SBOMS", "go": "GO_MODULES", "apk": "APK_PACKAGES",
		"npmjs": "NPM_PROXY", "central": "MAVEN_PROXY", "google": "MAVEN_PROXY", "golang": "GO_PROXY",
		"hub": "OCI_MIRROR", "quay": "OCI_MIRROR", "redhat": "OCI_MIRROR", "pypi": "PYPI_PROXY", "hf": "HUGGINGFACE_PROXY",
	}
	if len(got) != len(want) {
		t.Fatalf("seeded: %v", got)
	}
	for name, typ := range want {
		if got[name] != typ {
			t.Errorf("%s has type %q, want %q", name, got[name], typ)
		}
	}
	created := rows[0].CreatedAt
	if err := repositories.EnsureSeeds(ctx, env.Pool); err != nil {
		t.Fatal(err)
	}
	again, _ := env.Deps.Queries().ListRepositories(ctx)
	if len(again) != len(want) || again[0].CreatedAt != created {
		t.Fatalf("a second seed changed the rows: %d", len(again))
	}
}

func TestSeedCanBeTurnedOff(t *testing.T) {
	env := start(t, func(c *config.Config) { c.SeedRepositories = false })
	rows, _ := env.Deps.Queries().ListRepositories(context.Background())
	if len(rows) != 0 {
		t.Fatalf("seeded although turned off: %d rows", len(rows))
	}
}

func TestEnsureRoute(t *testing.T) {
	env := start(t, func(c *config.Config) { c.SeedRepositories = false })
	system := env.Idp.System(t)
	put := func(name, body string) (int, string) {
		res, out := env.Request(t, "PUT", "/artifacts/api/repositories/"+name, system, body)
		return res.StatusCode, out
	}
	// The wire form, the stored form and a padded mixed form are the same type.
	code, body := put("ci-baselines", `{"type":"ci-baselines"}`)
	var created struct {
		Repository struct{ Name, Type, CreatedAt string }
	}
	if code != 200 || json.Unmarshal([]byte(body), &created) != nil || created.Repository.Name != "ci-baselines" ||
		created.Repository.Type != "ci-baselines" || !strings.HasSuffix(created.Repository.CreatedAt, "Z") {
		t.Fatalf("create: %d %s", code, body)
	}
	for _, typ := range []string{"CI_BASELINES", " Ci-Baselines "} {
		code, again := put("ci-baselines", `{"type":"`+typ+`"}`)
		if code != 200 || again != body {
			t.Errorf("ensure with %q: %d %s (first: %s)", typ, code, again, body)
		}
	}
	if code, body := put("central", `{"type":"maven-proxy"}`); code != 200 || !strings.Contains(body, `"type":"maven-proxy"`) {
		t.Errorf("ensure proxy type: %d %s", code, body)
	}
	for name, c := range map[string]struct{ repo, body, want string }{
		"another type": {"ci-baselines", `{"type":"docs"}`, `{"message":"Repository 'ci-baselines' already exists with type CI_BASELINES"}`},
		"unknown type": {"x", `{"type":"no-such-type"}`, `{"message":"Unknown repository type: NO_SUCH_TYPE (registered: [APK_PACKAGES, CI_BASELINES, CI_SCREENSHOTS, CI_VIDEOS, DAEMON_BINARIES, DOCS, GO_MODULES, GO_PROXY, HUGGINGFACE_PROXY, MAVEN_PACKAGES, MAVEN_PROXY, NPM_PACKAGES, NPM_PROXY, OCI_IMAGES, OCI_MIRROR, PYPI_PROXY, SBOMS])"}`},
		"blank type":   {"x", `{"type":"  "}`, `{"message":"repository type is required"}`},
		"missing type": {"x", `{}`, `{"message":"repository type is required"}`},
		"not JSON":     {"x", `type=docs`, `{"message":"the request body is not JSON with a type"}`},
		"blank name":   {"%20", `{"type":"docs"}`, `{"message":"repository name is required"}`},
	} {
		code, body := put(c.repo, c.body)
		if code != 400 || body != c.want {
			t.Errorf("%s: %d %s", name, code, body)
		}
	}
}

// Who may call, as the Java service's tests have it.
func TestRoles(t *testing.T) {
	env := start(t, nil)
	for name, c := range map[string]struct {
		method, path, bearer string
		want                 int
	}{
		"a write without a token":   {"PUT", "/artifacts/api/repositories/x", "", 401},
		"an admin may not ensure":   {"PUT", "/artifacts/api/repositories/x", env.Idp.Admin(t), 403},
		"a CI run may not ensure":   {"PUT", "/artifacts/api/repositories/x", env.Idp.CIRun(t), 403},
		"an agent may not ensure":   {"PUT", "/artifacts/api/repositories/x", env.Idp.Agent(t), 403},
		"a service ensures":         {"PUT", "/artifacts/api/repositories/x", env.Idp.System(t), 200},
		"a list without a token":    {"GET", "/artifacts/api/repositories", "", 401},
		"an agent lists":            {"GET", "/artifacts/api/repositories", env.Idp.Agent(t), 200},
		"an admin lists":            {"GET", "/artifacts/api/repositories", env.Idp.Admin(t), 200},
		"a CI run lists":            {"GET", "/artifacts/api/repositories", env.Idp.CIRun(t), 200},
		"a service lists":           {"GET", "/artifacts/api/repositories", env.Idp.System(t), 200},
		"another role does nothing": {"GET", "/artifacts/api/repositories", env.Idp.Mint(t, []string{"qits:git:external"}, nil), 403},
	} {
		res, body := env.Request(t, c.method, c.path, c.bearer, `{"type":"docs"}`)
		if res.StatusCode != c.want {
			t.Errorf("%s: %d %s", name, res.StatusCode, body)
		}
	}
}

func TestListCountsFilesAndUsesAFamilysCounter(t *testing.T) {
	env := start(t, nil)
	ctx := context.Background()
	for _, name := range []string{"a.jar", "b.jar"} {
		path, err := repositories.Path(repositories.MavenPackages, "maven", "org", "x", "1.0", name)
		if err != nil {
			t.Fatal(err)
		}
		temp, err := env.Deps.Volume.Stage(ctx, strings.NewReader("12345"), blobfs.WriteOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := env.Deps.Files.Publish(ctx, temp, files.New{Path: path, Repository: "maven"}, nil); err != nil {
			t.Fatal(err)
		}
	}
	env.Deps.CountWith(repositories.NPMPackages.Key, func(context.Context, string) (int64, int64, error) { return 7, 700, nil })

	res, body := env.Request(t, "GET", "/artifacts/api/repositories", env.Idp.Agent(t), "")
	var list struct {
		Repositories []struct {
			Name, Type, CreatedAt string
			ItemCount             int64
			SizeBytes             *int64
		}
	}
	if res.StatusCode != 200 || json.Unmarshal([]byte(body), &list) != nil || len(list.Repositories) != 11 {
		t.Fatalf("list: %d %s", res.StatusCode, body)
	}
	if res.Header.Get("Content-Type") != "application/json" {
		t.Errorf("content type %q", res.Header.Get("Content-Type"))
	}
	seen := map[string]bool{}
	last := ""
	for _, r := range list.Repositories {
		if r.Name < last {
			t.Errorf("the list is not sorted by name: %s after %s", r.Name, last)
		}
		last, seen[r.Name] = r.Name, true
		switch r.Name {
		case "maven":
			if r.Type != "maven-packages" || r.ItemCount != 2 || *r.SizeBytes != 10 {
				t.Errorf("maven: %+v", r)
			}
		case "npm":
			if r.ItemCount != 7 || *r.SizeBytes != 700 {
				t.Errorf("npm, with a counter: %+v", r)
			}
		case "ci-baselines":
			if r.Type != "ci-baselines" || r.ItemCount != 0 || r.SizeBytes == nil || *r.SizeBytes != 0 {
				t.Errorf("ci-baselines: %+v", r)
			}
		}
	}
	if !seen["qits"] || !seen["go"] {
		t.Errorf("missing repositories: %v", seen)
	}
}

// Two processes ensure one name at once: both get the same row.
func TestConcurrentEnsure(t *testing.T) {
	pool := testkit.Database(t)
	ctx := context.Background()
	var wg sync.WaitGroup
	created := make([]string, 12)
	for i := range created {
		wg.Add(1)
		go func() {
			defer wg.Done()
			row, err := repositories.Ensure(ctx, pool, "shared", "docs")
			if err != nil {
				t.Error(err)
				return
			}
			created[i] = row.CreatedAt.Time.String()
		}()
	}
	wg.Wait()
	for _, c := range created {
		if c != created[0] {
			t.Fatalf("different rows: %v", created)
		}
	}
}

func TestFindAndPath(t *testing.T) {
	pool := testkit.Database(t)
	ctx := context.Background()
	if err := repositories.EnsureSeeds(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if row, err := repositories.Find(ctx, pool, "maven", repositories.MavenPackages); err != nil || row.Name != "maven" {
		t.Fatalf("find: %+v %v", row, err)
	}
	if _, err := repositories.Find(ctx, pool, "maven", repositories.NPMPackages); !errors.Is(err, repositories.ErrWrongType) {
		t.Fatalf("wrong type: %v", err)
	}
	if _, err := repositories.Find(ctx, pool, "nope", repositories.MavenPackages); !errors.Is(err, repositories.ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	if p, err := repositories.Path(repositories.GoModules, "go", "qits.wohlben.eu", "x", "@v", "v1.0.0.zip"); err != nil || p != "go/go/qits.wohlben.eu/x/@v/v1.0.0.zip" {
		t.Fatalf("path: %q %v", p, err)
	}
	if p, err := repositories.Path(repositories.CIBaselines, "ci-baselines", "ab", "abcdef"); err != nil || p != "blobs/ci-baselines/ab/abcdef" {
		t.Fatalf("path: %q %v", p, err)
	}
	for _, bad := range [][]string{{".."}, {"a/b"}, {""}, {"a\x00b"}} {
		if _, err := repositories.Path(repositories.MavenPackages, "maven", bad...); !errors.Is(err, blobfs.ErrBadPath) {
			t.Errorf("segment %q was accepted: %v", bad, err)
		}
	}
}
