package blobs

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

// age moves every stamp of the blob back, as no route can.
func age(t *testing.T, env *testkit.Env, id string, by time.Duration) {
	t.Helper()
	for _, sql := range []string{
		`UPDATE stored_file SET stored_at = stored_at - $2::interval, accessed_at = accessed_at - $2::interval WHERE sha256 = $1`,
		`UPDATE blobs_record SET created_at = created_at - $2::interval, accessed_at = accessed_at - $2::interval WHERE blob_id = $1`,
	} {
		if _, err := env.Pool.Exec(context.Background(), sql, id, by); err != nil {
			t.Fatal(err)
		}
	}
}

func onDisk(env *testkit.Env, id string) bool {
	_, err := os.Stat(filepath.Join(env.Data, "blobs", "ci-baselines", id[:2], id))
	return err == nil
}

func head(t *testing.T, env *testkit.Env, id string) int {
	t.Helper()
	res, _ := env.Request(t, "HEAD", base+"ci-baselines/blobs/"+id, env.Idp.CIRun(t), "")
	return res.StatusCode
}

func TestLastUseTakesTheLatestAndAllowsForTheTouchThrottle(t *testing.T) {
	at := func(hour int) pgtype.Timestamptz {
		return pgtype.Timestamptz{Time: time.Date(2026, 1, 2, hour, 0, 0, 0, time.UTC), Valid: true}
	}
	never := pgtype.Timestamptz{}
	for name, c := range map[string]struct {
		stored, fileAccessed, recorded, recordAccessed pgtype.Timestamptz
		want                                           int
	}{
		"stored alone":                {at(3), never, never, never, 3},
		"uploaded again":              {at(3), never, at(5), never, 5},
		"read: one hour later":        {at(3), at(5), at(4), never, 6},
		"a record's read":             {never, never, at(4), at(7), 8},
		"a read just before a record": {at(1), at(5), at(7), at(5), 7},
	} {
		if got := lastUse(c.stored, c.fileAccessed, c.recorded, c.recordAccessed); !got.Equal(at(c.want).Time) {
			t.Errorf("%s: %s", name, got)
		}
	}
	if !lastUse(never, never, never, never).IsZero() {
		t.Error("no stamp is no use")
	}
}

func TestUsesListsEachBlobOnceWithOrWithoutItsFile(t *testing.T) {
	env := start(t, nil)
	ctx := context.Background()
	both, _ := uploadOK(t, env, "ci-baselines", "", baselineMeta, []byte("wOF2both"))
	uploadOK(t, env, "ci-baselines", "", with(baselineMeta, "qits.path", "again"), []byte("wOF2both"))
	fileOnly, _ := uploadOK(t, env, "ci-baselines", "", baselineMeta, []byte("wOF2file"))
	uploadOK(t, env, "ci-screenshots", "image/svg+xml", screenshotMeta, []byte("<svg/>"))
	recordOnly := strings.Repeat("0", 64)
	if _, err := env.Pool.Exec(ctx, `DELETE FROM blobs_record WHERE blob_id = $1`, fileOnly); err != nil {
		t.Fatal(err)
	}
	if _, err := env.Pool.Exec(ctx, `INSERT INTO blobs_record (id, repository, blob_id, mediatype, size_bytes, created_at, source)
		VALUES ('old', 'ci-baselines', $1, 'image/png', 5, '2026-01-01T00:00:00Z', 'upstream')`, recordOnly); err != nil {
		t.Fatal(err)
	}
	uses, err := Uses(ctx, env.Pool, "ci-baselines")
	if err != nil || len(uses) != 3 {
		t.Fatalf("%+v %v", uses, err)
	}
	byID := map[string]Use{}
	for _, use := range uses {
		byID[use.BlobID] = use
	}
	if use := byID[both]; use.SizeBytes != 8 || use.Path != "blobs/ci-baselines/"+both[:2]+"/"+both || time.Since(use.LastUse) > time.Minute {
		t.Errorf("both: %+v", use)
	}
	if use := byID[fileOnly]; use.SizeBytes != 8 || use.Path == "" || use.LastUse.IsZero() {
		t.Errorf("a file with no record: %+v", use)
	}
	if use := byID[recordOnly]; use.SizeBytes != 5 || use.Path != "" || use.LastUse.Year() != 2026 {
		t.Errorf("a record with no file: %+v", use)
	}
	// Both odd kinds go too.
	since := time.Now().Add(time.Hour)
	for _, id := range []string{fileOnly, recordOnly} {
		if did, err := DeleteUnused(ctx, env.Deps, "ci-baselines", id, since); err != nil || did != Removed {
			t.Errorf("delete %s: %v %v", id, did, err)
		}
	}
	if uses, _ := Uses(ctx, env.Pool, "ci-baselines"); len(uses) != 1 {
		t.Errorf("left: %+v", uses)
	}
}

func TestDeleteUnusedKeepsWhatWasUsedSince(t *testing.T) {
	env := start(t, nil)
	ctx := context.Background()
	grace := 6 * time.Hour
	body := []byte("wOF2 a baseline")
	id, _ := uploadOK(t, env, "ci-baselines", "", baselineMeta, body)
	try := func() Deleted {
		t.Helper()
		did, err := DeleteUnused(ctx, env.Deps, "ci-baselines", id, time.Now().Add(-grace))
		if err != nil {
			t.Fatal(err)
		}
		return did
	}
	if try() != InUse {
		t.Error("a fresh upload went")
	}
	// The same bytes again: an old blob is young again, also when no new
	// record tells (a client cut off before it).
	age(t, env, id, 48*time.Hour)
	if again, existing := uploadOK(t, env, "ci-baselines", "", baselineMeta, body); again != id || !existing {
		t.Fatal("the upload was not a repeat")
	}
	if _, err := env.Pool.Exec(ctx, `DELETE FROM blobs_record WHERE created_at > now() - interval '1 hour'`); err != nil {
		t.Fatal(err)
	}
	if try() != InUse {
		t.Error("a repeated upload does not count as a use")
	}
	// HEAD on an old blob.
	age(t, env, id, 48*time.Hour)
	if head(t, env, id) != 200 || try() != InUse {
		t.Error("a HEAD does not protect the blob")
	}
	// A HEAD less than an hour after a recorded read writes nothing. The
	// recorded read is then 6 h 30 min old when the HEAD is 5 h 40 min old.
	age(t, env, id, 50*time.Minute)
	if head(t, env, id) != 200 {
		t.Fatal("HEAD")
	}
	age(t, env, id, 5*time.Hour+40*time.Minute)
	if try() != InUse {
		t.Error("the touch throttle lost a HEAD")
	}
	age(t, env, id, time.Hour)
	if !onDisk(env, id) || try() != Removed || onDisk(env, id) || head(t, env, id) != 404 || try() != Gone {
		t.Error("an unused blob did not go whole")
	}
	if n, _, _ := Count(ctx, env.Pool, "ci-baselines"); n != 0 {
		t.Errorf("%d records left", n)
	}
	if did, err := DeleteUnused(ctx, env.Deps, "ci-baselines", "no-hash", time.Now()); did != Gone || err != nil {
		t.Errorf("a malformed id: %v %v", did, err)
	}
	// The bytes can come back.
	if _, existing := uploadOK(t, env, "ci-baselines", "", baselineMeta, body); existing || !onDisk(env, id) {
		t.Error("the upload after the delete")
	}
}

// holding is a database whose next transaction stops before its commit.
type holding struct {
	app.DB
	reached, release chan struct{}
	once             sync.Once
}

func (h *holding) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := h.DB.Begin(ctx)
	hold := false
	h.once.Do(func() { hold = true })
	if hold {
		return &heldTx{tx, h}, err
	}
	return tx, err
}

type heldTx struct {
	pgx.Tx
	h *holding
}

func (t *heldTx) Commit(ctx context.Context) error {
	close(t.h.reached)
	<-t.h.release
	return t.Tx.Commit(ctx)
}

// A client that comes while the delete is under way: it waits, and gets an
// answer that is true. A HEAD says 404, so the client uploads; an upload
// stores the bytes again.
func TestAClientDuringTheDeleteIsNotLiedTo(t *testing.T) {
	for _, client := range []string{"HEAD", "POST"} {
		t.Run(client, func(t *testing.T) {
			env := start(t, nil)
			ctx := context.Background()
			body := []byte("wOF2 raced")
			id, _ := uploadOK(t, env, "ci-baselines", "", baselineMeta, body)
			age(t, env, id, 48*time.Hour)
			d := *env.Deps
			h := &holding{DB: env.Deps.DB, reached: make(chan struct{}), release: make(chan struct{})}
			d.DB = h
			deleted := make(chan Deleted, 1)
			go func() {
				did, err := DeleteUnused(ctx, &d, "ci-baselines", id, time.Now().Add(-6*time.Hour))
				if err != nil {
					t.Error(err)
				}
				deleted <- did
			}()
			<-h.reached
			token := env.Idp.CIRun(t)
			answer := make(chan int, 1)
			go func() {
				var res *http.Response
				if client == "HEAD" {
					res, _ = env.Request(t, "HEAD", base+"ci-baselines/blobs/"+id, token, "")
				} else {
					res, _ = post(t, env, "ci-baselines", token, "", baselineMeta, bytes.NewReader(body))
				}
				answer <- res.StatusCode
			}()
			// The client reaches the lock.
			for waiting := 0; waiting == 0; time.Sleep(5 * time.Millisecond) {
				if err := env.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE NOT granted`).Scan(&waiting); err != nil {
					t.Fatal(err)
				}
			}
			close(h.release)
			if did := <-deleted; did != Removed {
				t.Fatalf("the delete: %v", did)
			}
			if status := <-answer; client == "HEAD" && status != 404 || client == "POST" && status != 201 {
				t.Fatalf("%s answered %d", client, status)
			}
			if onDisk(env, id) != (client == "POST") {
				t.Errorf("the file after the %s", client)
			}
			uses, _ := Uses(ctx, env.Pool, "ci-baselines")
			if client == "POST" && (len(uses) != 1 || uses[0].Path == "" || head(t, env, id) != 200) {
				t.Errorf("after the upload: %+v", uses)
			}
		})
	}
}

// Many rounds without any staging: whoever got "stored" finds the blob.
func TestStoredMeansStoredWhileTheDeleteRuns(t *testing.T) {
	env := start(t, nil)
	ctx := context.Background()
	token := env.Idp.CIRun(t)
	for round := range 40 {
		body := []byte("wOF2 round " + itoa(round))
		id, _ := uploadOK(t, env, "ci-baselines", "", baselineMeta, body)
		age(t, env, id, 48*time.Hour)
		var wg sync.WaitGroup
		var yes [2]bool
		wg.Go(func() {
			if _, err := DeleteUnused(ctx, env.Deps, "ci-baselines", id, time.Now().Add(-6*time.Hour)); err != nil {
				t.Error(err)
			}
		})
		wg.Go(func() {
			res, _ := env.Request(t, "HEAD", base+"ci-baselines/blobs/"+id, token, "")
			yes[0] = res.StatusCode == 200
		})
		if round%2 == 0 {
			wg.Go(func() {
				res, _ := post(t, env, "ci-baselines", token, "", baselineMeta, bytes.NewReader(body))
				yes[1] = res.StatusCode == 201
			})
		}
		wg.Wait()
		if (yes[0] || yes[1]) && (!onDisk(env, id) || head(t, env, id) != 200) {
			t.Fatalf("round %d: a client heard yes (%v), and the blob is gone", round, yes)
		}
	}
}

// broken fails the statements that contain text.
type broken struct {
	app.DB
	text string
}

func (b broken) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if strings.Contains(sql, b.text) {
		return failedRow{}
	}
	return b.DB.QueryRow(ctx, sql, args...)
}

type failedRow struct{}

func (failedRow) Scan(...any) error { return context.DeadlineExceeded }

func (b broken) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if strings.Contains(sql, b.text) {
		return nil, context.DeadlineExceeded
	}
	return b.DB.Query(ctx, sql, args...)
}

func (b broken) Begin(ctx context.Context) (pgx.Tx, error) {
	if b.text == "begin" {
		return nil, context.DeadlineExceeded
	}
	tx, err := b.DB.Begin(ctx)
	return brokenTx{tx, b.text}, err
}

type brokenTx struct {
	pgx.Tx
	text string
}

func (b brokenTx) Exec(ctx context.Context, sql string, args ...any) (tag pgconn.CommandTag, err error) {
	if strings.Contains(sql, b.text) {
		return tag, context.DeadlineExceeded
	}
	return b.Tx.Exec(ctx, sql, args...)
}

func (b brokenTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if strings.Contains(sql, b.text) {
		return failedRow{}
	}
	return b.Tx.QueryRow(ctx, sql, args...)
}

func (b brokenTx) Commit(ctx context.Context) error {
	if b.text == "commit" {
		return context.DeadlineExceeded
	}
	return b.Tx.Commit(ctx)
}

func TestADeleteThatFailsRemovesNothing(t *testing.T) {
	env := start(t, nil)
	id, _ := uploadOK(t, env, "ci-baselines", "", baselineMeta, []byte("wOF2 stays"))
	for _, text := range []string{"begin", "-- name: LockPath", "-- name: LockStoredFile", "-- name: BlobsRecordUse",
		"-- name: BlobsDeleteRecords", "-- name: DeleteStoredFile", "commit"} {
		d := *env.Deps
		d.DB = broken{env.Deps.DB, text}
		if did, err := DeleteUnused(context.Background(), &d, "ci-baselines", id, time.Now().Add(time.Hour)); err == nil || did != Gone {
			t.Errorf("%s: %v %v", text, did, err)
		}
		if n, _, _ := Count(context.Background(), env.Pool, "ci-baselines"); n != 1 || head(t, env, id) != 200 {
			t.Fatalf("%s: the blob is damaged", text)
		}
	}
	if _, err := Uses(context.Background(), store.DBTX(broken{env.Deps.DB, "-- name: BlobsUses"}), "ci-baselines"); err == nil {
		t.Error("Uses hides an error")
	}
}

// A HEAD says "stored" only with a recorded use and a row that is still
// there. A GET still answers from the open file.
func TestHeadSaysYesOnlyForAProtectedBlob(t *testing.T) {
	for name, c := range map[string]struct {
		onTouch string
		want    int
	}{
		"the stamp cannot be written":            {`RAISE EXCEPTION 'no'`, 500},
		"a sweep took the row since it was read": {`DELETE FROM stored_file WHERE path = OLD.path; RETURN NULL`, 404},
	} {
		t.Run(name, func(t *testing.T) {
			env := start(t, nil)
			id, _ := uploadOK(t, env, "ci-baselines", "", baselineMeta, []byte("wOF2 asked"))
			age(t, env, id, 48*time.Hour)
			if _, err := env.Pool.Exec(context.Background(), `CREATE FUNCTION on_touch() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN `+c.onTouch+`; END $$;
				CREATE TRIGGER on_touch BEFORE UPDATE ON stored_file FOR EACH ROW EXECUTE FUNCTION on_touch()`); err != nil {
				t.Fatal(err)
			}
			if got := head(t, env, id); got != c.want {
				t.Errorf("HEAD: %d, want %d", got, c.want)
			}
			if c.want == 500 {
				if res, _ := env.Request(t, "GET", base+"ci-baselines/blobs/"+id, env.Idp.CIRun(t), ""); res.StatusCode != 200 {
					t.Errorf("GET: %d", res.StatusCode)
				}
			}
		})
	}
}

func TestFiles(t *testing.T) {
	env := start(t, nil)
	one, _ := uploadOK(t, env, "ci-baselines", "image/png", baselineMeta, png(1, 1, 1))
	two, _ := uploadOK(t, env, "ci-baselines", "", baselineMeta, []byte("wOF2two"))
	elsewhere, _ := uploadOK(t, env, "ci-screenshots", "image/png", screenshotMeta, png(1, 1, 2))
	got, err := Files(t.Context(), env.Pool, "ci-baselines", []string{one, two, elsewhere, strings.Repeat("0", 64), "../x"})
	if err != nil || len(got) != 2 || got[two] != (File{"blobs/ci-baselines/" + two[:2] + "/" + two, 7}) || got[one].Size != int64(len(png(1, 1, 1))) {
		t.Errorf("%+v %v", got, err)
	}
	if got, err := Files(t.Context(), env.Pool, "ci-baselines", nil); err != nil || len(got) != 0 {
		t.Errorf("no ids: %v %v", got, err)
	}
	if _, err := Files(t.Context(), env.Pool, "../x", []string{one}); err == nil {
		t.Error("a repository that is no directory name")
	}
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Files(ended, env.Pool, "ci-baselines", []string{one}); err == nil {
		t.Error("an ended request")
	}
}
