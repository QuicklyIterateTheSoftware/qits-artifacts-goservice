package server_test

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
	"qits.wohlben.eu/qits-integrations-golib/db"
)

// cancelledPool is a database whose every call is cancelled beneath its
// caller. hangUp runs first.
func cancelledPool(t *testing.T, hangUp func()) *db.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig("postgres://nobody@127.0.0.1:1/none")
	if err != nil {
		t.Fatal(err)
	}
	cfg.BeforeConnect = func(context.Context, *pgx.ConnConfig) error { hangUp(); return context.Canceled }
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return &db.Pool{Pool: pool}
}

// serveHangingUp sends one request to h and returns the answer and the log.
// The database call beneath is cancelled; the caller has left by then when
// leaves is set, else it waits.
func serveHangingUp(t *testing.T, leaves bool, method, path, bearer, body string, build func(*db.Pool, *slog.Logger) http.Handler) (*httptest.ResponseRecorder, string) {
	t.Helper()
	ctx, leave := context.WithCancel(context.Background())
	defer leave()
	hangUp := leave
	if !leaves {
		hangUp = func() {}
	}
	var logs bytes.Buffer
	h := build(cancelledPool(t, hangUp), slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+bearer)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if leaves != (ctx.Err() != nil) {
		t.Fatalf("%s %s never reached the database: %d %s", method, path, rec.Code, rec.Body)
	}
	return rec, logs.String()
}

// A request its own caller cancelled is no ERROR; a call beneath that is
// cancelled while the caller waits is one (qits-4800). One row per helper
// that logs a failure.
func TestOnlyACallerWhoLeftIsNoError(t *testing.T) {
	env := start(t)
	agent := env.Idp.Agent(t)
	build := func(pool *db.Pool, log *slog.Logger) http.Handler {
		// A volume of its own: the image registry is kept per volume, with
		// the database it was opened on.
		env.Deps.DB, env.Deps.Log, env.Deps.Volume = pool, log, testkit.Volume(t)
		env.Deps.Config.SeedRepositories = false
		mux := http.NewServeMux()
		env.Register(mux)
		return mux
	}
	for _, c := range []struct {
		path, msg string
		status    int
	}{
		{"/artifacts/api/repositories", "listing the repositories failed", 500},
		{"/artifacts/api/inventory/files", "list the stored files failed", 500},
		{"/artifacts/api/repositories/npm/packages", "reading repository npm failed", 500},
		{"/artifacts/api/repositories/ci-screenshots/blobs", "reading repository ci-screenshots failed", 500},
		{"/artifacts/maven/maven/g/a/1/a-1.pom", "maven: repository lookup failed", 500},
		{"/artifacts/npm/npm/left-pad", "npm: GET /artifacts/npm/npm/left-pad failed", 500},
		{"/artifacts/go/go/example.test/m/@v/list", "go repository lookup failed", 500},
		{"/artifacts/docs/docs/site", "docs: reading the repository failed", 500},
		{"/docs/site/-/1/", "docs: reading a file for a page failed", 500},
		{"/artifacts/sboms/maven/x", "finding the sbom repository failed", 500},
		{"/artifacts/daemons/x/1", "finding the daemon repository failed", 500},
		{"/artifacts/apk/x/1", "finding the apk repository failed", 500},
		{"/artifacts/content-hashes/npm/x/-/newest", "content-hash read failed", 500},
		{"/v2/qits/x/tags/list", "oci: could not read the repository row", 503},
	} {
		t.Run(c.path, func(t *testing.T) {
			for _, leaves := range []bool{true, false} {
				want, never := `level=ERROR msg="`+c.msg, `level=DEBUG msg="`+c.msg
				if leaves {
					want, never = never, "level=ERROR"
				}
				rec, logs := serveHangingUp(t, leaves, "GET", c.path, agent, "", build)
				if rec.Code != c.status || !strings.Contains(logs, want) || strings.Contains(logs, never) {
					t.Errorf("caller leaves=%t: %d, want %d and %q, never %q: %s", leaves, rec.Code, c.status, want, never, logs)
				}
			}
		})
	}
}
