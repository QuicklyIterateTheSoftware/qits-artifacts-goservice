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
