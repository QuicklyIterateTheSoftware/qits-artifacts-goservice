package releaseorigin_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/releaseorigin"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
	eventstream "qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/pgtest"
)

// fakeEvents is a stand-in qits-events: the paged list read over a log in
// memory, as the eventstream library's own test fake does it.
type fakeEvents struct {
	t     *testing.T
	srv   *httptest.Server
	mu    sync.Mutex
	log   []eventstream.Frame
	reads []string
}

func newFakeEvents(t *testing.T) *fakeEvents {
	f := &fakeEvents{t: t}
	f.srv = httptest.NewServer(http.HandlerFunc(f.list))
	t.Cleanup(f.srv.Close)
	return f
}

// add puts an event in the log. payload is the event's JSON, as a string.
func (f *fakeEvents) add(id, name, occurredAt, payload string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log = append(f.log, eventstream.Frame{ID: id, Name: name, OccurredAt: at(occurredAt), Payload: payload})
	sort.SliceStable(f.log, func(i, j int) bool {
		a, b := f.log[i], f.log[j]
		if !a.OccurredAt.Equal(b.OccurredAt) {
			return a.OccurredAt.Before(b.OccurredAt)
		}
		return a.ID < b.ID
	})
}

func (f *fakeEvents) list(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Method != http.MethodGet || r.URL.Path != "/events/api/events" {
		f.t.Errorf("qits-events got %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
		return
	}
	f.reads = append(f.reads, r.URL.RawQuery)
	if r.Header.Get("Authorization") != "Bearer events-token" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	q := r.URL.Query()
	names := map[string]bool{}
	for _, s := range strings.Split(q.Get("name"), ",") {
		names[s] = true
	}
	if q.Get("order") != "stored" {
		f.t.Errorf("a read that is not a catch-up page: %s", r.URL.RawQuery)
	}
	// The log is kept in storage order. A cursor is the id of the last row
	// read; the page holds the rows stored after it.
	from := 0
	if c := q.Get("cursor"); c != "" {
		from = -1
		for i, e := range f.log {
			if e.ID == c {
				from = i + 1
			}
		}
		if from < 0 {
			http.Error(w, "bad cursor", http.StatusBadRequest)
			return
		}
	}
	var match []eventstream.Frame
	for _, e := range f.log[from:] {
		if q.Get("name") == "" || names[e.Name] {
			match = append(match, e)
		}
	}
	limit, _ := strconv.Atoi(q.Get("limit"))
	out := struct {
		Events     []eventstream.Frame `json:"events"`
		NextCursor *string             `json:"nextCursor"`
	}{Events: match}
	if limit > 0 && len(match) > limit {
		out.Events = match[:limit]
		c := out.Events[limit-1].ID
		out.NextCursor = &c
	}
	if out.Events == nil {
		out.Events = []eventstream.Frame{}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

type eventsToken struct{}

func (eventsToken) Token(context.Context) (string, error) { return "events-token", nil }

// eventstreamDB is a second, fresh database (a schema of the package's
// Postgres) with only the eventstream library's tables: the claims and the
// watermark, apart from the artifacts tables.
func eventstreamDB(t *testing.T) *db.Pool {
	t.Helper()
	url := pgtest.DSN(t)
	ctx := context.Background()
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	schema := "es_" + hex.EncodeToString(b)
	admin, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, "create schema "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "drop schema "+schema+" cascade")
		admin.Close()
	})
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := db.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err := db.Migrate(ctx, pool, eventstream.Migrations, db.MigrateOptions{}); err != nil {
		t.Fatal(err)
	}
	return pool
}

// world is the listener on a real bus: a fake qits-events, the artifacts
// database and the eventstream database.
type world struct {
	t         *testing.T
	events    *fakeEvents
	artifacts *db.Pool
	es        *db.Pool
	deps      *app.Deps
	bus       *eventstream.Bus
	now       time.Time
}

func newWorld(t *testing.T) *world {
	w := &world{t: t, events: newFakeEvents(t), artifacts: testkit.Database(t), es: eventstreamDB(t),
		now: at("2026-12-08T09:00:00Z")}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	w.deps = &app.Deps{DB: w.artifacts, Log: log, Now: func() time.Time { return w.now }}
	bus, err := eventstream.New(eventstream.Options{
		EventsURL: w.events.srv.URL,
		Tokens:    eventsToken{},
		DB:        w.es,
		Logger:    log,
		Listeners: releaseorigin.Family().Listeners(w.deps),
	})
	if err != nil {
		t.Fatal(err)
	}
	w.bus = bus
	return w
}

// sweep catches the listener up once and returns its result.
func (w *world) sweep() eventstream.Result {
	w.t.Helper()
	results := w.bus.CatchUp(context.Background())
	if len(results) != 1 || results[0].ConsumerID != "artifacts-release-origins-3" {
		w.t.Fatalf("catch-up results: %+v", results)
	}
	return results[0]
}

// caughtUp sweeps and expects the head of the log with n events handled.
func (w *world) caughtUp(n int) {
	w.t.Helper()
	if r := w.sweep(); r.Status != eventstream.ReachedHead || r.Handled != n {
		w.t.Fatalf("catch-up = %s, %d handled, %v; want REACHED_HEAD, %d handled", r.Status, r.Handled, r.Err, n)
	}
}

// rows lists the table as "type|name|version|request|repository|project|recorded_at".
func (w *world) rows() []string {
	w.t.Helper()
	rows, err := w.artifacts.Query(context.Background(), `select package_type, package_name, version,
		coalesce(release_request_qualified_id, '<null>'), coalesce(repository_name, '<null>'),
		coalesce(project_slug, '<null>'), recorded_at
		from release_origin order by package_type, package_name, version`)
	if err != nil {
		w.t.Fatal(err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var typ, name, version, request, repository, project string
		var recorded time.Time
		if err := rows.Scan(&typ, &name, &version, &request, &repository, &project, &recorded); err != nil {
			w.t.Fatal(err)
		}
		out = append(out, strings.Join([]string{typ, name, version, request, repository, project, httpkit.Instant(recorded)}, "|"))
	}
	return out
}

func (w *world) wantRows(want ...string) {
	w.t.Helper()
	got := w.rows()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		w.t.Errorf("release_origin holds\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// claims is how many events the listener has claimed.
func (w *world) claims() int {
	w.t.Helper()
	var n int
	if err := w.es.QueryRow(context.Background(),
		`select count(*) from consumed_event where listener_id = 'artifacts-release-origins-3'`).Scan(&n); err != nil {
		w.t.Fatal(err)
	}
	return n
}

// watermark is the id of the event the listener has read up to.
func (w *world) watermark() string {
	w.t.Helper()
	var id *string
	if err := w.es.QueryRow(context.Background(),
		`select event_id from consumer_watermark where listener_id = 'artifacts-release-origins-3'`).Scan(&id); err != nil {
		w.t.Fatal(err)
	}
	if id == nil {
		return ""
	}
	return *id
}

const full = `{"repoName":"qits-ci-service","repoId":"8c5c1c0e-0000-4000-8000-000000000001","projectId":"qits",` +
	`"version":"2026.1208.90000","packageType":"docker","packageName":"qits/qits-ci",` +
	`"releaseRequestQualifiedId":"qits-ci-service-rr-12","more":{"a":[1]}}`

func TestListenerShape(t *testing.T) {
	ls := releaseorigin.Family().Listeners(&app.Deps{Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if len(ls) != 1 {
		t.Fatalf("%d listeners", len(ls))
	}
	l := ls[0]
	if l.ConsumerID != "artifacts-release-origins-3" || strings.Join(l.Names, ",") != "SoftwareRelease,RepositoryRenamed" ||
		!l.ReplayFromEpoch || l.Selects == nil || l.Handle == nil {
		t.Errorf("listener = %+v", l)
	}
}

func TestOneEventMakesOneRow(t *testing.T) {
	w := newWorld(t)
	// The log is older than the consumer: it is read from the start.
	w.events.add("e1", "SoftwareRelease", "2026-01-01T00:00:00Z", full)
	w.events.add("e0", "BuildSuccessful", "2026-01-01T00:00:01Z", full)
	w.caughtUp(1)
	w.wantRows("docker|qits/qits-ci|2026.1208.90000|qits-ci-service-rr-12|qits-ci-service|qits|2026-12-08T09:00:00Z")
	if w.claims() != 1 || w.watermark() != "e1" {
		t.Errorf("%d claims, watermark %q", w.claims(), w.watermark())
	}
	// The catch-up read is the one the Java service makes.
	if got := w.events.reads[0]; got != "limit=200&name=SoftwareRelease%2CRepositoryRenamed&order=stored" {
		t.Errorf("first read: %s", got)
	}

	// The same event again: the claim is there, nothing changes.
	w.now = w.now.Add(time.Hour)
	w.caughtUp(0)
	w.wantRows("docker|qits/qits-ci|2026.1208.90000|qits-ci-service-rr-12|qits-ci-service|qits|2026-12-08T09:00:00Z")
}

// Delivery is at least once: the row can commit and the claim not. Then the
// same event id comes again and must change nothing.
func TestRedeliveryAfterALostClaimChangesNothing(t *testing.T) {
	w := newWorld(t)
	w.events.add("e1", "SoftwareRelease", "2026-01-01T00:00:00Z", full)
	w.caughtUp(1)
	ctx := context.Background()
	if _, err := w.es.Exec(ctx, `delete from consumed_event`); err != nil {
		t.Fatal(err)
	}
	if _, err := w.es.Exec(ctx, `delete from consumer_watermark`); err != nil {
		t.Fatal(err)
	}
	w.now = w.now.Add(time.Hour)
	w.caughtUp(1)
	w.wantRows("docker|qits/qits-ci|2026.1208.90000|qits-ci-service-rr-12|qits-ci-service|qits|2026-12-08T09:00:00Z")
}

func TestTwoEventsFillANullColumnAndNeverOverwrite(t *testing.T) {
	w := newWorld(t)
	w.events.add("e1", "SoftwareRelease", "2026-01-01T00:00:00Z",
		`{"repoName":"app","version":"1","packageType":"npm","packageName":"@qits/app"}`)
	w.caughtUp(1)
	w.wantRows("npm|@qits/app|1|<null>|app|<null>|2026-12-08T09:00:00Z")

	w.now = w.now.Add(time.Hour)
	w.events.add("e2", "SoftwareRelease", "2026-01-02T00:00:00Z",
		`{"repoName":"renamed","version":"1","packageType":"npm","packageName":"@qits/app","releaseRequestQualifiedId":"app-rr-4"}`)
	w.caughtUp(1)
	// The request id is filled; the repository name and recorded_at stay.
	w.wantRows("npm|@qits/app|1|app-rr-4|app|<null>|2026-12-08T09:00:00Z")

	w.events.add("e3", "SoftwareRelease", "2026-01-03T00:00:00Z",
		`{"repoName":"third","version":"1","packageType":"npm","packageName":"@qits/app","releaseRequestQualifiedId":"app-rr-9"}`)
	w.caughtUp(1)
	w.wantRows("npm|@qits/app|1|app-rr-4|app|<null>|2026-12-08T09:00:00Z")
}

func TestOrderOfEventsDoesNotMatter(t *testing.T) {
	request := `{"version":"1","packageType":"maven","packageName":"eu.wohlben.qits:lib","releaseRequestQualifiedId":"lib-rr-1"}`
	repository := `{"version":"1","packageType":"maven","packageName":"eu.wohlben.qits:lib","repoName":"lib"}`
	const want = "maven|eu.wohlben.qits:lib|1|lib-rr-1|lib|<null>|2026-12-08T09:00:00Z"

	// The event with the release request first, then the one with only repoName.
	a := newWorld(t)
	a.events.add("e1", "SoftwareRelease", "2026-01-01T00:00:00Z", request)
	a.caughtUp(1)
	a.wantRows("maven|eu.wohlben.qits:lib|1|lib-rr-1|<null>|<null>|2026-12-08T09:00:00Z")
	a.events.add("e2", "SoftwareRelease", "2026-01-02T00:00:00Z", repository)
	a.caughtUp(1)
	a.wantRows(want)

	// The other order, in one page.
	b := newWorld(t)
	b.events.add("e1", "SoftwareRelease", "2026-01-01T00:00:00Z", repository)
	b.events.add("e2", "SoftwareRelease", "2026-01-02T00:00:00Z", request)
	b.caughtUp(2)
	b.wantRows(want)
}

// A later event fills a project that is still null, and never overwrites one.
// It fills it only for the recorded repository: a row never pairs one
// project's repository with another project (qits-5116).
func TestTheProjectOfARowIsTheProjectOfItsRepository(t *testing.T) {
	event := func(more string) string {
		return `{"version":"1","packageType":"npm","packageName":"@qits/app",` + more + `}`
	}
	for _, c := range []struct {
		name   string
		events []string
		// want is "request|repository|project".
		want string
	}{
		{"a second event of the same repository fills the project",
			[]string{`"repoName":"app"`, `"repoName":"app","projectId":"alpha"`}, "<null>|app|alpha"},
		{"another project's repository of the same name changes nothing",
			[]string{`"repoName":"app","projectId":"alpha"`, `"repoName":"app","projectId":"beta"`}, "<null>|app|alpha"},
		{"another project's other repository changes nothing",
			[]string{`"repoName":"app","projectId":"alpha"`, `"repoName":"other","projectId":"beta"`}, "<null>|app|alpha"},
		{"another repository's project is not filled in",
			[]string{`"repoName":"app"`, `"repoName":"other","projectId":"beta","releaseRequestQualifiedId":"other-rr-1"`}, "other-rr-1|app|<null>"},
		{"a project without a repository is not filled in",
			[]string{`"repoName":"app"`, `"projectId":"beta","releaseRequestQualifiedId":"x-rr-1"`}, "x-rr-1|app|<null>"},
		{"a row without a repository takes the repository and its project together",
			[]string{`"releaseRequestQualifiedId":"app-rr-1"`, `"repoName":"app","projectId":"alpha"`}, "app-rr-1|app|alpha"},
		{"a project without a repository is not recorded, so a later repository keeps its own",
			[]string{`"projectId":"beta","releaseRequestQualifiedId":"x-rr-1"`, `"repoName":"app","projectId":"alpha"`}, "x-rr-1|app|alpha"},
		{"nor does it lend its project to a later repository without one",
			[]string{`"projectId":"beta","releaseRequestQualifiedId":"x-rr-1"`, `"repoName":"app"`}, "x-rr-1|app|<null>"},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t)
			for i, more := range c.events {
				w.events.add("e"+strconv.Itoa(i), "SoftwareRelease", "2026-01-01T00:00:00Z", event(more))
			}
			w.caughtUp(len(c.events))
			w.wantRows("npm|@qits/app|1|" + c.want + "|2026-12-08T09:00:00Z")
		})
	}
}

// The database of a service that ran before the project was recorded: the
// former consumer has read the whole log and its rows have no project. The new
// consumer id reads the log again from the start and fills them; the former
// one's watermark and claims stay and change nothing.
func TestTheNewConsumerReadsTheLogAgainAndFillsTheProject(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.events.add("e1", "SoftwareRelease", "2026-01-01T00:00:00Z", full)
	exec := func(pool *db.Pool, sql string) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	const former = "artifacts-release-origins"
	exec(w.es, `insert into consumed_event values ('`+former+`', 'e1', '2026-12-01T00:00:00Z')`)
	exec(w.es, `insert into consumer_watermark values ('`+former+`', '2026-01-01T00:00:00Z', 'e1')`)
	exec(w.artifacts, `insert into release_origin (package_type, package_name, version, release_request_qualified_id, repository_name, recorded_at)
		values ('docker', 'qits/qits-ci', '2026.1208.90000', 'qits-ci-service-rr-12', 'qits-ci-service', '2026-12-01T00:00:00Z')`)

	w.caughtUp(1)
	w.wantRows("docker|qits/qits-ci|2026.1208.90000|qits-ci-service-rr-12|qits-ci-service|qits|2026-12-01T00:00:00Z")
	w.caughtUp(0)
	var left int
	if err := w.es.QueryRow(ctx, `select (select count(*) from consumed_event where listener_id = '`+former+`')
		+ (select count(*) from consumer_watermark where listener_id = '`+former+`')`).Scan(&left); err != nil || left != 2 {
		t.Errorf("%d rows of the former consumer, %v; want both", left, err)
	}
}

func TestIncompleteAndUnreadablePayloadsStoreNothing(t *testing.T) {
	w := newWorld(t)
	for i, payload := range []string{
		`not json`,
		`[1,2]`,
		`{"version":{"a":1},"packageType":"npm","packageName":"x","repoName":"r"}`, // a field that is no string
		``,
		`null`,
		`{}`,
		`{"version":"1","packageType":"npm","packageName":"x"}`,                                               // no origin
		`{"version":"1","packageType":"npm","packageName":"x","repoName":" ","releaseRequestQualifiedId":""}`, // blank origins
		`{"version":"1","packageType":"npm","packageName":"x","repoName":null,"releaseRequestQualifiedId":null}`,
		`{"packageType":"npm","packageName":"x","repoName":"r"}`,                   // no version
		`{"version":"1","packageName":"x","repoName":"r"}`,                         // no type
		`{"version":"1","packageType":"\t ","packageName":"x","repoName":"r"}`,     // blank type
		`{"version":"1","packageType":"npm","packageName":"","repoName":"r"}`,      // blank name
		`{"version":"1","packageType":"npm","repoId":"x","projectId":"qits"}`,      // only ids
		`{"version":"1","packageType":"npm","packageName":"x","projectId":"qits"}`, // only a project
	} {
		w.events.add("bad-"+strconv.Itoa(100+i), "SoftwareRelease", "2026-01-01T00:00:00Z", payload)
	}
	// A good event behind them: they do not block it.
	w.events.add("good", "SoftwareRelease", "2026-01-02T00:00:00Z", full)
	w.caughtUp(1)
	w.wantRows("docker|qits/qits-ci|2026.1208.90000|qits-ci-service-rr-12|qits-ci-service|qits|2026-12-08T09:00:00Z")
	// Only the good event has a claim, and the watermark passed them all.
	if w.claims() != 1 || w.watermark() != "good" {
		t.Errorf("%d claims, watermark %q; want 1 and \"good\"", w.claims(), w.watermark())
	}
}

// Only unselected events: the watermark still moves to the end.
func TestUnreadablePayloadsDoNotBlockTheWatermark(t *testing.T) {
	w := newWorld(t)
	w.events.add("bad-1", "SoftwareRelease", "2026-01-01T00:00:00Z", `{"version":`)
	w.events.add("bad-2", "SoftwareRelease", "2026-01-02T00:00:00Z", `{"version":"1"}`)
	w.caughtUp(0)
	w.wantRows()
	if w.claims() != 0 || w.watermark() != "bad-2" {
		t.Errorf("%d claims, watermark %q; want 0 and \"bad-2\"", w.claims(), w.watermark())
	}
}

func TestHandlerFailureLeavesTheEventOwed(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.events.add("e1", "SoftwareRelease", "2026-01-01T00:00:00Z", full)
	w.caughtUp(1)
	w.events.add("e2", "SoftwareRelease", "2026-01-02T00:00:00Z",
		`{"repoName":"app","version":"2","packageType":"npm","packageName":"@qits/app"}`)
	w.events.add("e3", "SoftwareRelease", "2026-01-03T00:00:00Z",
		`{"repoName":"app","version":"3","packageType":"npm","packageName":"@qits/app"}`)

	// The artifacts database cannot take the row.
	if _, err := w.artifacts.Exec(ctx, `alter table release_origin rename to release_origin_away`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		r := w.sweep()
		if r.Status != eventstream.Failed || r.Handled != 0 || r.Err == nil || !strings.Contains(r.Err.Error(), "e2") {
			t.Fatalf("catch-up with a broken database = %s, %d handled, %v; want FAILED on e2", r.Status, r.Handled, r.Err)
		}
		// No claim for e2, and the watermark did not pass it.
		if w.claims() != 1 || w.watermark() != "e1" {
			t.Fatalf("%d claims, watermark %q; want 1 and \"e1\"", w.claims(), w.watermark())
		}
	}
	if _, err := w.artifacts.Exec(ctx, `alter table release_origin_away rename to release_origin`); err != nil {
		t.Fatal(err)
	}
	// A later sweep stores what was owed.
	w.now = w.now.Add(time.Hour)
	w.caughtUp(2)
	w.wantRows(
		"docker|qits/qits-ci|2026.1208.90000|qits-ci-service-rr-12|qits-ci-service|qits|2026-12-08T09:00:00Z",
		"npm|@qits/app|2|<null>|app|<null>|2026-12-08T10:00:00Z",
		"npm|@qits/app|3|<null>|app|<null>|2026-12-08T10:00:00Z")
	if w.claims() != 3 || w.watermark() != "e3" {
		t.Errorf("%d claims, watermark %q; want 3 and \"e3\"", w.claims(), w.watermark())
	}
}

func TestValuesAreTrimmedAndTheTypeLowerCased(t *testing.T) {
	w := newWorld(t)
	w.events.add("e1", "SoftwareRelease", "2026-01-01T00:00:00Z",
		`{"repoName":" Qits-App\n","version":"\t1.0-RC1 ","packageType":" DoCKer ","packageName":"  Qits/App ","releaseRequestQualifiedId":" Qits-App-rr-1 "}`)
	w.events.add("e3", "SoftwareRelease", "2026-01-03T00:00:00Z",
		`{"repoName":"app","projectId":"\t alpha ","version":"1","packageType":"npm","packageName":"@qits/app"}`)
	w.events.add("e4", "SoftwareRelease", "2026-01-04T00:00:00Z",
		`{"repoName":"app","projectId":" ","version":"2","packageType":"npm","packageName":"@qits/app"}`)
	// A blank value is no value; a number is read as its text.
	w.events.add("e2", "SoftwareRelease", "2026-01-02T00:00:00Z",
		`{"repoName":"  ","version":2,"packageType":"GO","packageName":"qits.example/Mod","releaseRequestQualifiedId":"mod-rr-2"}`)
	w.caughtUp(4)
	w.wantRows(
		"docker|Qits/App|1.0-RC1|Qits-App-rr-1|Qits-App|<null>|2026-12-08T09:00:00Z",
		"go|qits.example/Mod|2|mod-rr-2|<null>|<null>|2026-12-08T09:00:00Z",
		"npm|@qits/app|1|<null>|app|alpha|2026-12-08T09:00:00Z",
		"npm|@qits/app|2|<null>|app|<null>|2026-12-08T09:00:00Z")
}

// More events than one page: every page is read and the watermark ends at
// the last event.
func TestReplayReadsEveryPage(t *testing.T) {
	w := newWorld(t)
	for i := range 450 {
		w.events.add("e"+strconv.Itoa(1000+i), "SoftwareRelease", "2026-01-01T00:00:00Z",
			`{"repoName":"app","version":"`+strconv.Itoa(1000+i)+`","packageType":"npm","packageName":"@qits/app"}`)
	}
	w.caughtUp(450)
	if got := len(w.rows()); got != 450 {
		t.Errorf("%d rows, want 450", got)
	}
	if w.watermark() != "e1449" || len(w.events.reads) != 3 {
		t.Errorf("watermark %q after %d reads; want e1449 after 3", w.watermark(), len(w.events.reads))
	}
}

// logLines collects the listener's log.
type logLines struct {
	mu    sync.Mutex
	lines []string
}

func (l *logLines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, string(p))
	return len(p), nil
}

func (l *logLines) all() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "")
}

// A value longer than its column can never be stored. The event is settled
// with a warning and does not block the events behind it.
func TestValuesTooLongForTheirColumnAreSkipped(t *testing.T) {
	w := newWorld(t)
	logged := &logLines{}
	w.deps.Log = slog.New(slog.NewTextHandler(logged, nil))
	event := func(typ, name, version, request, repository, project string) string {
		raw, _ := json.Marshal(map[string]string{"packageType": typ, "packageName": name, "version": version,
			"releaseRequestQualifiedId": request, "repoName": repository, "projectId": project})
		return string(raw)
	}
	long := func(n int) string { return strings.Repeat("x", n) }
	tooLong := map[string]string{
		"long-1-type":       event(long(33), "n", "1", "rr-1", "repo", "p"),
		"long-2-name":       event("npm", long(1025), "1", "rr-1", "repo", "p"),
		"long-3-version":    event("npm", "n", long(129), "rr-1", "repo", "p"),
		"long-4-request":    event("npm", "n", "1", long(256), "repo", "p"),
		"long-5-repository": event("npm", "n", "1", "", long(256), "p"),
		"long-7-project":    event("npm", "n", "1", "rr-1", "repo", long(256)),
		"long-8-nul":        event("npm", "n", "1", "rr-1", "repo", "p\x00"),
		"long-6-nul":        event("npm", "n\x00", "1", "rr-1", "repo", "p"),
	}
	for id, payload := range tooLong {
		w.events.add(id, "SoftwareRelease", "2026-01-01T00:00:00Z", payload)
	}
	// The widths are in characters: 128 two-byte characters fit, and so
	// does every value at its limit. White space around a value does not count.
	umlauts := strings.Repeat("ä", 128)
	w.events.add("fits-1", "SoftwareRelease", "2026-01-02T00:00:00Z", event("  "+long(32)+" ", long(1024), umlauts, long(255), long(255), " "+long(255)+" "))
	w.events.add("good", "SoftwareRelease", "2026-01-03T00:00:00Z", full)
	// A database without UTF-8 (SQL_ASCII, as initdb picks without a
	// locale) counts bytes: there the umlauts do not fit, and the event is
	// settled with a warning instead of blocking the events behind it.
	var encoding string
	if err := w.artifacts.QueryRow(context.Background(), "show server_encoding").Scan(&encoding); err != nil {
		t.Fatal(err)
	}
	countsCharacters := encoding == "UTF8"
	w.caughtUp(2)
	wantRows := []string{"docker|qits/qits-ci|2026.1208.90000|qits-ci-service-rr-12|qits-ci-service|qits|2026-12-08T09:00:00Z"}
	if countsCharacters {
		wantRows = append(wantRows, long(32)+"|"+long(1024)+"|"+umlauts+"|"+long(255)+"|"+long(255)+"|"+long(255)+"|2026-12-08T09:00:00Z")
	}
	w.wantRows(wantRows...)
	if w.claims() != 2 || w.watermark() != "good" {
		t.Errorf("%d claims, watermark %q; want 2 and \"good\"", w.claims(), w.watermark())
	}
	// A second sweep has nothing left to do.
	w.caughtUp(0)

	// The warning names the event, the field and the lengths, not the value.
	log := logged.all()
	wantLog := []string{
		"SoftwareRelease long-1-type cannot be stored and is skipped: packageType has 33 characters, the column takes 32",
		"long-2-name cannot be stored and is skipped: packageName has 1025 characters, the column takes 1024",
		"long-3-version cannot be stored and is skipped: version has 129 characters, the column takes 128",
		"long-4-request cannot be stored and is skipped: releaseRequestQualifiedId has 256 characters, the column takes 255",
		"long-5-repository cannot be stored and is skipped: repoName has 256 characters, the column takes 255",
		"long-7-project cannot be stored and is skipped: projectId has 256 characters, the column takes 255",
		"long-8-nul cannot be stored and is skipped: projectId has a NUL character",
		"long-6-nul cannot be stored and is skipped: packageName has a NUL character",
	}
	if !countsCharacters {
		wantLog = append(wantLog, "SoftwareRelease fits-1 cannot be stored and is skipped")
	}
	for _, want := range wantLog {
		if !strings.Contains(log, want) {
			t.Errorf("the log lacks %q", want)
		}
	}
	if strings.Contains(log, long(33)) {
		t.Error("the log holds a value that was too long")
	}

	// Handle itself settles such an event: nil, and no row.
	listener := releaseorigin.Family().Listeners(w.deps)[0]
	for id, payload := range tooLong {
		f := eventstream.Frame{ID: id, Name: "SoftwareRelease", Payload: payload}
		if listener.Selects(f) {
			t.Errorf("%s is selected", id)
		}
		if err := listener.Handle(context.Background(), nil, f); err != nil {
			t.Errorf("Handle of %s: %v", id, err)
		}
	}
	if n := len(w.rows()); n != len(wantRows) {
		t.Errorf("%d rows after Handle, want %d", n, len(wantRows))
	}
}
