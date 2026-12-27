package gc

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/docs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/ingress"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

// Docs versions published from a list of baselines (qits-5507) are hard links
// to the blobs. The sweep needs no rule for that.

// listOf is the list with one file per baseline.
func listOf(contents ...string) string {
	var files []string
	for _, content := range contents {
		files = append(files, fmt.Sprintf(`{"path":"%s.json","sha256":"%s","size":%d}`, content, baselineID(content), len(`{"baseline":"`+content+`"}`)))
	}
	return `{"files":[` + strings.Join(files, ",") + `]}`
}

func TestASweptBaselineStaysInTheDocsThatLinkIt(t *testing.T) {
	env := realStore(t, testkit.Options{}, nil)
	p := publisherOf(t, env)
	for _, content := range []string{"named", "unnamed"} {
		must(t, p.baseline(content))
	}
	must(t, p.put("PUT", "/artifacts/docs/docs/listed/-/2026.1.1", []byte(listOf("named", "unnamed")), "application/json"))
	ageEverything(t, env, 30*24*time.Hour)
	if _, done := swept(t, env, withBaselines(e2ePins, baselinePins(time.Now(), baselineID("named")))); done.Error != nil || num(done.DeletedCount) != 1 {
		t.Fatalf("sweep: %+v", done)
	}
	if res, _ := env.Request(t, "GET", "/artifacts/api/repositories/ci-baselines/blobs/"+baselineID("unnamed"), env.Idp.CIRun(t), ""); res.StatusCode != 404 {
		t.Errorf("the unnamed baseline: %d", res.StatusCode)
	}
	for _, content := range []string{"named", "unnamed"} {
		if res, body := env.Request(t, "GET", "/artifacts/docs/docs/listed/-/2026.1.1/"+content+".json", env.Idp.Agent(t), ""); res.StatusCode != 200 || body != `{"baseline":"`+content+`"}` {
			t.Errorf("%s: %d %s", content, res.StatusCode, body)
		}
	}
	rowsAndFilesAgree(t, env)
}

// slowCommit calls before just before each commit.
type slowCommit struct {
	app.DB
	before func()
}

func (s slowCommit) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := s.DB.Begin(ctx)
	return slowTx{tx, s.before}, err
}

type slowTx struct {
	pgx.Tx
	before func()
}

func (s slowTx) Commit(ctx context.Context) error {
	s.before()
	return s.Tx.Commit(ctx)
}

// A linked file has the blob's age, so the grace window does not protect it
// while its publish is open. The claim of its path does.
func TestTheOrphanSweepWaitsForAPublishOfOldBaselines(t *testing.T) {
	env, g := start(t, testkit.Options{}, nil, nil, storeFamilies()...)
	must(t, publisherOf(t, env).baseline("old"))
	old := time.Now().Add(-30 * 24 * time.Hour)
	id := baselineID("old")
	if err := os.Chtimes(env.Data+"/blobs/ci-baselines/"+id[:2]+"/"+id, old, old); err != nil {
		t.Fatal(err)
	}
	walked := make(chan orphansFound, 1)
	other := *env.Deps
	other.Guard = &ingress.PublishGuard{}
	other.DB = slowCommit{env.Deps.DB, func() {
		go func() { walked <- g.orphans(context.Background(), engine.GraceAt(time.Now(), time.Hour), true) }()
		select {
		case found := <-walked:
			t.Errorf("the sweep did not wait for the publish: %+v", found.orphanReport)
			walked <- found
		case <-time.After(300 * time.Millisecond):
		}
	}}
	mux := http.NewServeMux()
	docs.Register(mux, &other)
	req := httptest.NewRequest("PUT", "/artifacts/docs/docs/listed/-/1.0", strings.NewReader(listOf("old")))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != 201 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if found := <-walked; found.Error != nil || found.Removed != 0 {
		t.Errorf("the sweep: %+v", found.orphanReport)
	}
	if res, body := env.Request(t, "GET", "/artifacts/docs/docs/listed/-/1.0/old.json", env.Idp.Agent(t), ""); res.StatusCode != 200 || body != `{"baseline":"old"}` {
		t.Errorf("%d %s", res.StatusCode, body)
	}
	rowsAndFilesAgree(t, env)
}
