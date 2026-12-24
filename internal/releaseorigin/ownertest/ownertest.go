// Package ownertest holds a wire family to the owner rule of
// releaseorigin.MayPublish (qits-5191, qits-5196): the same scenario for every
// kind of package. Only tests import it.
package ownertest

import (
	"context"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/releaseorigin"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

// The ids of the two repositories: the name's owner, and the one that takes
// the name by mistake.
const (
	OwnerID = "01a2a7d8-8362-7054-9796-265cd9afdeed"
	OtherID = "1de18b75-0fc4-4488-80bc-da41c7b78450"
)

// Token is a CI run's token of a repository; "" names none, as the
// bootstrap's token does.
func Token(t testing.TB, env *testkit.Env, repository string) string {
	claims := map[string]any{"sub": "tok-ci-run", "project": "p"}
	if repository != "" {
		claims["repository"] = repository
	}
	return env.Idp.Mint(t, []string{testkit.RoleCIRun}, claims)
}

// Released records a release of repository id, as the event of qits-release does.
func Released(t testing.TB, env *testkit.Env, packageType, name, id, repository, project string, n int) {
	t.Helper()
	o := releaseorigin.Origin{PackageType: packageType, PackageName: name, Version: "2026.1224." + strconv.Itoa(n),
		RepositoryName: &repository, RepositoryID: &id, ProjectSlug: &project}
	if err := releaseorigin.Record(context.Background(), env.Deps, o); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond) // recorded_at orders the releases
}

// Kind is one kind of package and how its client publishes it.
type Kind struct {
	// Type and Name are what a release calls the package; Free is another name.
	Type, Name, Free string
	// Noun is the kind in the sentence of the refusal.
	Noun string
	// Publish uploads release n of name with a bearer and answers the status and
	// the text the client got. It runs in parallel too.
	Publish func(name string, n int, bearer string) (int, string)
	// Stored says whether release n of name can be read.
	Stored func(name string, n int) bool
}

// Run is the scenario.
func Run(t *testing.T, env *testkit.Env, k Kind) {
	at := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	renamed := func(name string) {
		t.Helper()
		at = at.Add(time.Minute)
		if err := releaseorigin.RecordRename(context.Background(), env.Deps, releaseorigin.Rename{RepositoryID: OwnerID, Name: name, At: at}); err != nil {
			t.Fatal(err)
		}
	}
	passes := func(name string, n int, repository string) {
		t.Helper()
		if status, text := k.Publish(name, n, Token(t, env, repository)); status != 201 || !k.Stored(name, n) {
			t.Errorf("%s %d by %q: %d %s, want 201 and stored", name, n, repository, status, text)
		}
	}
	refused := func(n int, repository, owner string) {
		t.Helper()
		status, text := k.Publish(k.Name, n, Token(t, env, repository))
		if want := "the " + k.Noun + " name '" + k.Name + "' belongs to the repository " + owner + ","; status != 403 || !strings.Contains(text, want) {
			t.Errorf("%s %d by %q: %d %q, want 403 and %q", k.Name, n, repository, status, text, want)
		}
		if k.Stored(k.Name, n) {
			t.Errorf("the refused release %d of %s is stored", n, k.Name)
		}
		if left, _ := os.ReadDir(env.Deps.Config.TempDir()); len(left) != 0 {
			t.Errorf("the refused release %d left %d temp files", n, len(left))
		}
	}

	// A name nobody released is free, and the first release takes it.
	passes(k.Name, 1, OwnerID)
	Released(t, env, k.Type, k.Name, OwnerID, "qits-owner", "qits", 1)
	refused(2, OtherID, "qits/qits-owner")
	passes(k.Name, 2, strings.ToUpper(OwnerID))
	passes(k.Free, 1, OtherID)

	// The bootstrap's token names no repository: no release.
	passes(k.Name, 3, "")

	// A rename keeps the name with its owner.
	renamed("qits-renamed")
	passes(k.Name, 4, OwnerID)
	refused(5, OtherID, "qits/qits-renamed")

	// Releases in parallel: two of the owner and one of another repository, and
	// two repositories that both release a free name for the first time.
	var wg sync.WaitGroup
	for _, p := range []struct {
		name       string
		n          int
		repository string
		want       int
	}{{k.Name, 5, OwnerID, 201}, {k.Name, 6, OwnerID, 201}, {k.Name, 7, OtherID, 403}, {k.Free, 2, OwnerID, 201}, {k.Free, 3, OtherID, 201}} {
		token := Token(t, env, p.repository)
		wg.Go(func() {
			if status, text := k.Publish(p.name, p.n, token); status != p.want || k.Stored(p.name, p.n) != (p.want == 201) {
				t.Errorf("in parallel, %s %d by %s: %d %s, want %d", p.name, p.n, p.repository, status, text, p.want)
			}
		})
	}
	wg.Wait()

	// Archiving the owner hands the name over, and it stays there after an unarchive.
	renamed("archived_qits-renamed")
	passes(k.Name, 8, OtherID)
	Released(t, env, k.Type, k.Name, OtherID, "qits-other", "qits", 8)
	renamed("qits-renamed")
	refused(9, OwnerID, "qits/qits-other")
	passes(k.Name, 9, OtherID)
}
