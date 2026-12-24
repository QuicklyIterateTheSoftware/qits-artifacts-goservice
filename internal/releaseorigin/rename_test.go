package releaseorigin_test

import (
	"context"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/releaseorigin"
)

func release(repoID, repoName, version string) string {
	return `{"repoName":"` + repoName + `","repoId":"` + repoID + `","projectId":"qits","version":"` + version +
		`","packageType":"docker","packageName":"qits/x"}`
}

func renamed(repoID, newName string) string {
	return `{"projectId":"qits","repositoryId":"` + repoID + `","oldName":"x","newName":"` + newName + `","renamedAt":"2026-01-01T00:00:00Z"}`
}

// names is each version of docker qits/x with the name the reads give it.
func (w *world) names() string {
	w.t.Helper()
	ctx := context.Background()
	publishers, err := releaseorigin.Publishers(ctx, w.artifacts, "docker", "qits/x")
	if err != nil {
		w.t.Fatal(err)
	}
	var out []string
	for _, v := range []string{"1", "2", "3", "4"} {
		if p, ok := publishers[v]; ok {
			out = append(out, v+"="+p.Repository)
		}
	}
	return strings.Join(out, " ")
}

// The repository r1 was called x and is y now; r2 took the name x afterwards.
func TestARenamedRepositorysVersionsHaveItsPresentName(t *testing.T) {
	w := newWorld(t)
	w.events.add("e1", "SoftwareRelease", "2026-01-01T00:00:00Z", release("r1", "x", "1"))
	w.caughtUp(1)
	if got := w.names(); got != "1=x" {
		t.Fatalf("before the rename: %s", got)
	}
	w.events.add("e2", "RepositoryRenamed", "2026-01-02T00:00:00Z", renamed("r1", "y"))
	w.events.add("e3", "SoftwareRelease", "2026-01-03T00:00:00Z", release("r2", "x", "2"))
	w.events.add("e4", "SoftwareRelease", "2026-01-04T00:00:00Z", release("r1", "y", "3"))
	w.caughtUp(3)
	if got := w.names(); got != "1=y 2=x 3=y" {
		t.Errorf("after the rename: %s", got)
	}
	// A release from before the rename that is delivered after it.
	w.events.add("e5", "SoftwareRelease", "2026-01-05T00:00:00Z", release("r1", "x", "4"))
	w.caughtUp(1)
	if got := w.names(); got != "1=y 2=x 3=y 4=y" {
		t.Errorf("after a late release: %s", got)
	}
}

func TestTheLatestRenameCounts(t *testing.T) {
	w := newWorld(t)
	w.events.add("e1", "SoftwareRelease", "2026-01-01T00:00:00Z", release("r1", "x", "1"))
	w.caughtUp(1)
	for _, r := range []releaseorigin.Rename{
		{RepositoryID: "r1", Name: "z", At: at("2026-01-03T00:00:00Z")},
		{RepositoryID: "r1", Name: "y", At: at("2026-01-02T00:00:00Z")},
	} {
		if err := releaseorigin.RecordRename(context.Background(), w.deps, r); err != nil {
			t.Fatal(err)
		}
	}
	if got := w.names(); got != "1=z" {
		t.Errorf("an older rename won: %s", got)
	}
}

// Rows of the former consumer have no id. The replay fills it, and brings the
// renames of the past; a row whose release is no longer in the log keeps the
// name of its release, also when a renamed repository had that name.
func TestRenamesOfThePastAreFollowed(t *testing.T) {
	w := newWorld(t)
	for _, version := range []string{"1", "2"} {
		if _, err := w.artifacts.Exec(context.Background(), `insert into release_origin (package_type, package_name, version, repository_name, project_slug, recorded_at)
			values ('docker', 'qits/x', $1, 'x', 'qits', '2026-12-01T00:00:00Z')`, version); err != nil {
			t.Fatal(err)
		}
	}
	w.events.add("e1", "SoftwareRelease", "2026-01-01T00:00:00Z", release("r1", "x", "1"))
	w.events.add("e2", "RepositoryRenamed", "2026-01-02T00:00:00Z", renamed("r1", "y"))
	w.caughtUp(2)
	if got := w.names(); got != "1=y 2=x" {
		t.Errorf("after the replay: %s", got)
	}
}

func TestIncompleteRenamesAreSettled(t *testing.T) {
	w := newWorld(t)
	w.events.add("e1", "RepositoryRenamed", "2026-01-01T00:00:00Z", `{"newName":"y"}`)
	w.events.add("e2", "RepositoryRenamed", "2026-01-01T00:00:01Z", `{"repositoryId":"r1","newName":" "}`)
	w.events.add("e3", "RepositoryRenamed", "2026-01-01T00:00:02Z", `not json`)
	w.events.add("e4", "RepositoryRenamed", "2026-01-01T00:00:03Z", renamed("r1", strings.Repeat("y", 256)))
	w.caughtUp(0)
	var n int
	if err := w.artifacts.QueryRow(context.Background(), `select count(*) from releaseorigin_rename`).Scan(&n); err != nil || n != 0 {
		t.Errorf("%d renames kept, %v", n, err)
	}
}

// The route shows the present name in the list and for one version.
func TestTheRouteShowsThePresentName(t *testing.T) {
	env := start(t)
	id, name, project := "r1", "x", "qits"
	ctx := context.Background()
	if err := releaseorigin.Record(ctx, env.Deps, releaseorigin.Origin{PackageType: "docker", PackageName: "qits/x", Version: "1",
		RepositoryName: &name, ProjectSlug: &project, RepositoryID: &id}); err != nil {
		t.Fatal(err)
	}
	if err := releaseorigin.RecordRename(ctx, env.Deps, releaseorigin.Rename{RepositoryID: id, Name: "y", At: at("2026-01-02T00:00:00Z")}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		query("packageType", "docker", "packageName", "qits/x"),
		query("packageType", "docker", "packageName", "qits/x", "version", "1"),
	} {
		res, body := env.Request(t, "GET", path, env.Idp.Agent(t), "")
		if res.StatusCode != 200 || !strings.Contains(body, `"repositoryName":"y"`) {
			t.Errorf("GET %s = %d %s", path, res.StatusCode, body)
		}
	}
}
