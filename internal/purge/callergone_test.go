package purge

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-integrations-golib/db"
)

// leaving is the database of a caller who hangs up when the first
// transaction of the purge is committed.
type leaving struct {
	*db.Pool
	leave func()
}

func (l leaving) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := l.Pool.Begin(ctx)
	return leavingTx{tx, l.leave}, err
}

type leavingTx struct {
	pgx.Tx
	leave func()
}

func (x leavingTx) Commit(ctx context.Context) error {
	err := x.Tx.Commit(ctx)
	x.leave()
	return err
}

// The caller hangs up in the middle: the purge still takes all it would have
// taken (qits-4800). A second call would not: it finds no version of a maven
// artifact to go by, and leaves the artifact's own files.
func TestAPurgeWhoseCallerLeavesIsFinished(t *testing.T) {
	want := start(t, FamilyWith(noGrace()))
	seed(want, seedOptions{})
	want.removed("x", both)

	w := start(t, FamilyWith(noGrace()))
	seed(w, seedOptions{})
	ctx, leave := context.WithCancel(context.Background())
	defer leave()
	pool := w.env.Deps.DB
	w.env.Deps.DB = leaving{w.env.Pool, leave}
	r := httptest.NewRequestWithContext(ctx, "POST", "/artifacts/api/applications/x/purge", strings.NewReader(both))
	r.Header.Set("Authorization", "Bearer "+w.env.Idp.System(t))
	mux := http.NewServeMux()
	w.env.Register(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, r)
	w.env.Deps.DB = pool
	if ctx.Err() == nil {
		t.Fatalf("the caller never left: %d %s", rec.Code, rec.Body)
	}
	if rec.Code != http.StatusOK {
		t.Errorf("the purge ended with %d: %s", rec.Code, rec.Body)
	}
	equal(t, "what stays", sortedKeys(w.state()), sortedKeys(want.state()))
}

var _ app.DB = leaving{}
