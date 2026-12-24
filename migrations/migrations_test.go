package migrations_test

import (
	"context"
	"strings"
	"testing"
	"testing/fstest"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
	"qits.wohlben.eu/qits-artifacts-goservice/migrations"
	"qits.wohlben.eu/qits-integrations-golib/db"
)

func TestMain(m *testing.M) { testkit.Main(m) }

func TestBlocksDoNotOverlapAndCoverEveryFile(t *testing.T) {
	last := 0
	tables := map[string]bool{}
	for _, b := range migrations.Blocks {
		if b.From <= last || b.To < b.From {
			t.Errorf("block %s (%d-%d) overlaps the one before it", b.Name, b.From, b.To)
		}
		if tables[b.Table] {
			t.Errorf("history table %s is used twice", b.Table)
		}
		tables[b.Table] = true
		last = b.To
	}
	entries, err := migrations.FS.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if _, ok := migrations.BlockOf(e.Name()); !ok {
			t.Errorf("%s is in no block", e.Name())
		}
	}
	if b, _ := migrations.BlockOf("V0001__base.sql"); b.Name != "base" {
		t.Errorf("V0001 is in block %q", b.Name)
	}
	if b, _ := migrations.BlockOf("V0250__npm_x.sql"); b.Name != "npm" {
		t.Errorf("V0250 is in block %q", b.Name)
	}
}

func TestApplyMakesTheBaseTablesAndIsIdempotent(t *testing.T) {
	pool := testkit.Database(t) // has applied every block once
	n, err := migrations.Apply(context.Background(), pool)
	if err != nil || n != 0 {
		t.Fatalf("a second run applied %d files: %v", n, err)
	}
	var tables int
	if err := pool.QueryRow(context.Background(),
		"select count(*) from information_schema.tables where table_schema = current_schema() and table_name in ('repository', 'stored_file')").Scan(&tables); err != nil || tables != 2 {
		t.Fatalf("base tables: %d, %v", tables, err)
	}
}

// The rows from before the first project other than qits (2026-12-23T18:24:58Z)
// get the project qits, the later ones none (qits-5116). The two files, and
// the later ones, run a second time here, through the migrator, on rows as a running service had them.
func TestTheProjectOfTheRowsFromBeforeTheSecondProject(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	const before, cutoff = "2026-12-23T18:24:57.999Z", "2026-12-23T18:24:58Z"
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("alter table release_origin drop column project_slug, drop column repository_id")
	exec("drop table releaseorigin_rename")
	exec("delete from schema_migrations_later")

	for _, row := range []struct {
		name                string
		request, repository any
		recordedAt          string
	}{
		{"before", nil, "x-service", before},
		{"before, no repository", "x-rr-1", nil, before},
		{"at the cut-off", nil, "x-service", cutoff},
	} {
		exec(`insert into release_origin (package_type, package_name, version, release_request_qualified_id, repository_name, recorded_at)
			values ('npm', $1, '1', $2, $3, $4::text::timestamptz)`, row.name, row.request, row.repository, row.recordedAt)
	}
	exec("insert into repository (name, type) values ('docs', 'DOCS')")
	for _, row := range [][3]string{
		{"before", `{"git.repository.name":"x-service","git.branch.name":"main"}`, before},
		{"before, no repository", `{"git.branch.name":"main"}`, before},
		{"before, with a project", `{"git.repository.name":"x-service","qits.project.slug":"alpha"}`, before},
		{"at the cut-off", `{"git.repository.name":"x-service"}`, cutoff},
	} {
		exec(`insert into docs_site (repository, name, version, file_count, total_bytes, published_at, stored_at, meta)
			values ('docs', $1, '1', 1, 1, $2::text::timestamptz, $2::text::timestamptz, $3::text::jsonb)`, row[0], row[2], row[1])
	}

	if n, err := migrations.Apply(ctx, pool); err != nil || n < 2 {
		t.Fatalf("applied %d files, %v; want at least the two", n, err)
	}
	read := func(query string) string {
		t.Helper()
		var out string
		if err := pool.QueryRow(ctx, query).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	if got, want := read(`select string_agg(package_name || ': ' || coalesce(project_slug, '<null>'), E'\n' order by package_name collate "C") from release_origin`),
		"at the cut-off: <null>\nbefore: qits\nbefore, no repository: <null>"; got != want {
		t.Errorf("release_origin:\n%s\nwant\n%s", got, want)
	}
	if got, want := read(`select string_agg(name || ': ' || meta::text, E'\n' order by name collate "C") from docs_site`),
		`at the cut-off: {"git.repository.name": "x-service"}
before: {"git.branch.name": "main", "qits.project.slug": "qits", "git.repository.name": "x-service"}
before, no repository: {"git.branch.name": "main"}
before, with a project: {"qits.project.slug": "alpha", "git.repository.name": "x-service"}`; got != want {
		t.Errorf("docs_site:\n%s\nwant\n%s", got, want)
	}
}

// Why each block has its own history table: with one shared history the
// migrator refuses a file below the newest applied version, so the family
// with the lower block could never release after the one with the higher
// block. With a table per block, the order of releases does not matter.
func TestAFamilyMayMigrateAfterAHigherBlockDid(t *testing.T) {
	ctx := context.Background()
	// Two blocks no family owns (V9100 and V9200), each with its own history
	// table: the database of the test has every real block applied already.
	const lowFile, highFile = "V9100__low_things.sql", "V9200__high_things.sql"
	for _, name := range []string{lowFile, highFile} {
		if b, ok := migrations.BlockOf(name); ok {
			t.Fatalf("%s is in the block of %s; the test needs numbers no family owns", name, b.Name)
		}
	}
	high := fstest.MapFS{highFile: {Data: []byte("create table test_high_things (id int)")}}
	low := fstest.MapFS{lowFile: {Data: []byte("create table test_low_things (id int)")}}

	pool := testkit.Database(t)
	if _, err := db.Migrate(ctx, pool, high, db.MigrateOptions{Table: "schema_migrations_test_high"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Migrate(ctx, pool, low, db.MigrateOptions{Table: "schema_migrations_test_low"}); err != nil {
		t.Fatalf("the lower block could not migrate after the higher one: %v", err)
	}

	shared := testkit.Database(t)
	if _, err := db.Migrate(ctx, shared, high, db.MigrateOptions{Table: "one_history"}); err != nil {
		t.Fatal(err)
	}
	_, err := db.Migrate(ctx, shared, fstest.MapFS{lowFile: low[lowFile], highFile: high[highFile]}, db.MigrateOptions{Table: "one_history"})
	if err == nil || !strings.Contains(err.Error(), "older than the newest applied version") {
		t.Fatalf("one shared history accepted an out-of-order file (the blocks would not be needed): %v", err)
	}
}
