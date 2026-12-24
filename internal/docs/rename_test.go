package docs_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/docs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/releaseorigin"
)

// The repository r1 published as x and was renamed to y. Only a version whose
// release names the same repository has the new name.
func TestADocsVersionHasThePresentNameOfItsRepository(t *testing.T) {
	env := start(t, nil)
	ctx := context.Background()
	record := func(version, id, repository, project string) {
		t.Helper()
		if err := releaseorigin.Record(ctx, env.Deps, releaseorigin.Origin{PackageType: "docs", PackageName: "@contracts/x", Version: version,
			RepositoryName: &repository, ProjectSlug: &project, RepositoryID: &id}); err != nil {
			t.Fatal(err)
		}
	}
	bundle := site(t, map[string]string{"a.txt": "a"})
	meta := func(project string) map[string]string {
		m := map[string]string{docs.MetaRepository: "x"}
		if project != "" {
			m[docs.MetaProject] = project
		}
		return m
	}
	publish(t, env, "@contracts/x", "1", bundle, meta("qits")) // no release on record
	publish(t, env, "@contracts/x", "2", bundle, meta("qits"))
	record("2", "r2", "x", "qits") // the repository that took the name
	publish(t, env, "@contracts/x", "3", bundle, meta("other"))
	record("3", "r1", "x", "qits") // the metadata names another project
	publish(t, env, "@contracts/x", "4", bundle, meta(""))
	record("4", "r1", "x", "qits")
	publish(t, env, "@contracts/x", "5", bundle, meta("qits"))
	record("5", "r1", "x", "qits")
	publish(t, env, "@contracts/x", "6", bundle, nil)
	record("6", "r1", "x", "qits") // nothing sent, nothing shown
	if err := releaseorigin.RecordRename(ctx, env.Deps, releaseorigin.Rename{RepositoryID: "r1", Name: "y", At: time.Now()}); err != nil {
		t.Fatal(err)
	}

	want := map[string]string{"1": "x", "2": "x", "3": "x", "4": "y", "5": "y", "6": ""}
	all, err := docs.Versions(ctx, env.Pool, "docs")
	if err != nil {
		t.Fatal(err)
	}
	ofSite, err := docs.SiteVersions(ctx, env.Pool, "docs", "@contracts/x")
	if err != nil || len(all) != 6 || len(ofSite) != 6 {
		t.Fatalf("%d and %d versions, %v", len(all), len(ofSite), err)
	}
	for _, v := range append(all, ofSite...) {
		if v.Meta[docs.MetaRepository] != want[v.Version] {
			t.Errorf("version %s names %q, want %q", v.Version, v.Meta[docs.MetaRepository], want[v.Version])
		}
	}
	for path, has := range map[string]string{
		"/artifacts/docs/docs/@contracts/x/-/5":                        `"git.repository.name":"y"`,
		"/artifacts/docs/docs/@contracts/x?meta.git.repository.name=y": `"version":"5"`,
	} {
		if res, body := env.Request(t, "GET", path, env.Idp.Agent(t), ""); res.StatusCode != 200 || !strings.Contains(body, has) {
			t.Errorf("GET %s = %d %s", path, res.StatusCode, body)
		}
	}
}
