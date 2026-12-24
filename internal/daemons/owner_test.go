package daemons

import (
	"context"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/releaseorigin"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

const (
	ownerID = "01a2a7d8-8362-7054-9796-265cd9afdeed"
	otherID = "1de18b75-0fc4-4488-80bc-da41c7b78450"
)

// A daemon name belongs to the repository that released its newest version.
func TestAnotherRepositoryCannotPublishTheName(t *testing.T) {
	env := start(t, nil)
	ctx := context.Background()
	put := func(name, version, repository string, want int) string {
		t.Helper()
		claims := map[string]any{"sub": "tok-ci-run", "project": "p"}
		if repository != "" {
			claims["repository"] = repository
		}
		token := env.Idp.Mint(t, []string{testkit.RoleCIRun}, claims)
		res, out := send(t, env, "PUT", Mount+"/"+name+"/"+version, token, []byte(name+version), false)
		if res.StatusCode != want {
			t.Errorf("%s %s by %q: %d %s, want %d", name, version, repository, res.StatusCode, out, want)
		}
		return out
	}
	released := func(name, version, id, repository, project string) {
		t.Helper()
		o := releaseorigin.Origin{PackageType: "daemon", PackageName: name, Version: version, RepositoryName: &repository, ProjectSlug: &project}
		if id != "" {
			o.RepositoryID = &id
		}
		if err := releaseorigin.Record(ctx, env.Deps, o); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond) // recorded_at orders the releases
	}
	at := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	renamed := func(id, name string) {
		t.Helper()
		at = at.Add(time.Minute)
		if err := releaseorigin.RecordRename(ctx, env.Deps, releaseorigin.Rename{RepositoryID: id, Name: name, At: at}); err != nil {
			t.Fatal(err)
		}
	}

	// The first release takes the name.
	put("nodes-join", "1", ownerID, 201)
	released("nodes-join", "1", ownerID, "nodes-control-goservice", "nodes")
	out := put("nodes-join", "2", otherID, 403)
	if !strings.Contains(out, "'nodes-join' belongs to the repository nodes/nodes-control-goservice,") {
		t.Errorf("the refusal says %q", out)
	}
	if _, stored, err := Find(ctx, env.Deps.DB, Repository, "nodes-join", "2"); stored || err != nil {
		t.Errorf("the refused version is stored: %v %v", stored, err)
	}
	put("nodes-join", "2", strings.ToUpper(ownerID), 201)
	put("nodes-join", "2", ownerID, 409) // a second attempt of the same release is told as before
	put("another-name", "1", otherID, 201)

	// The bootstrap's token names no repository.
	put("nodes-join", "3", "", 201)

	// A rename keeps the name with its owner.
	renamed(ownerID, "nodes-control-service")
	put("nodes-join", "4", ownerID, 201)
	if out := put("nodes-join", "5", otherID, 403); !strings.Contains(out, "nodes/nodes-control-service,") {
		t.Errorf("the refusal says %q", out)
	}

	// Archiving the owner hands the name over, and it stays there after an unarchive.
	renamed(ownerID, "archived_nodes-control-service")
	put("nodes-join", "5", otherID, 201)
	released("nodes-join", "5", otherID, "qits-other", "qits")
	renamed(ownerID, "nodes-control-service")
	put("nodes-join", "6", ownerID, 403)
	put("nodes-join", "6", otherID, 201)

	// A release from before ids were recorded names no owner, also not an older one.
	released("old", "1", otherID, "qits-other", "qits")
	released("old", "2", "", "qits-old", "qits")
	put("old", "3", ownerID, 201)

	// Another kind of package of the same name says nothing about the daemon.
	npm := releaseorigin.Origin{PackageType: "npm", PackageName: "tool", Version: "1", RepositoryName: ptr("x"), RepositoryID: ptr(otherID)}
	if err := releaseorigin.Record(ctx, env.Deps, npm); err != nil {
		t.Fatal(err)
	}
	put("tool", "1", ownerID, 201)
}

func ptr(s string) *string { return &s }
