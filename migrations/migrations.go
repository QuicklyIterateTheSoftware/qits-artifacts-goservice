// Package migrations holds the schema: V<4 digits>__<name>.sql files in this
// directory, split into one block of version numbers per family, and one
// block, later, for everything new since V1900.
//
// Each block has its own history table, so the families' files are applied
// independently: a family may release a migration after another family with
// a higher block already did. (With one shared history the migrator refuses a
// file whose version is below the newest applied one.) Inside a block,
// versions only go up. Never edit an applied file; add a new one.
//
// The families' blocks are closed (qits-5116): add every new file to later. The
// release refuses a file whose version is not above all of main's in this
// directory ("check migration versions"), so no family can add to its own
// block once a higher one has a file.
package migrations

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"regexp"
	"strconv"

	"qits.wohlben.eu/qits-integrations-golib/db"
)

//go:embed *.sql
var FS embed.FS

// Block is one family's range of versions and its history table.
type Block struct {
	// Name is the family, the same as its package under internal/.
	Name string
	// From and To are the first and last version of the block.
	From, To int
	// Table is the history table. Never rename one: it is storage.
	Table string
}

// Blocks are the reserved ranges, in the order they are applied. A family's
// tables may reference the base tables and nothing of another family.
var Blocks = []Block{
	{"base", 1, 99, "schema_migrations"},
	{"maven", 100, 199, "schema_migrations_maven"},
	{"npm", 200, 299, "schema_migrations_npm"},
	{"gomod", 300, 399, "schema_migrations_gomod"},
	{"oci", 400, 499, "schema_migrations_oci"},
	{"docs", 500, 599, "schema_migrations_docs"},
	{"sbom", 600, 699, "schema_migrations_sbom"},
	{"daemons", 700, 799, "schema_migrations_daemons"},
	{"contenthash", 800, 899, "schema_migrations_contenthash"},
	{"blobs", 900, 999, "schema_migrations_blobs"},
	{"explorer", 1000, 1099, "schema_migrations_explorer"},
	{"releaseorigin", 1100, 1199, "schema_migrations_releaseorigin"},
	{"gc", 1200, 1299, "schema_migrations_gc"},
	{"purge", 1300, 1399, "schema_migrations_purge"},
	// The retired migration from the Java service. Its code is gone; V1401
	// drops its tables.
	{"backfill", 1400, 1499, "schema_migrations_backfill"},
	{"apk", 1500, 1599, "schema_migrations_apk"},
	{"mirror", 1600, 1699, "schema_migrations_mirror"},
	{"pypi", 1700, 1799, "schema_migrations_pypi"},
	{"huggingface", 1800, 1899, "schema_migrations_huggingface"},
	// Every new file of any family. It is applied last, so a file here may
	// change the tables of its family's block.
	{"later", 1900, 8999, "schema_migrations_later"},
}

var versioned = regexp.MustCompile(`^V([0-9]{4})__`)

// BlockOf returns the block a migration file belongs to.
func BlockOf(file string) (Block, bool) {
	m := versioned.FindStringSubmatch(file)
	if m == nil {
		return Block{}, false
	}
	v, _ := strconv.Atoi(m[1])
	for _, b := range Blocks {
		if v >= b.From && v <= b.To {
			return b, true
		}
	}
	return Block{}, false
}

// Files is the block's view of the embedded files: only its own versions.
func (b Block) Files() fs.FS { return blockFS{b} }

type blockFS struct{ b Block }

func (f blockFS) Open(name string) (fs.File, error) { return FS.Open(name) }

func (f blockFS) ReadFile(name string) ([]byte, error) { return FS.ReadFile(name) }

func (f blockFS) ReadDir(name string) ([]fs.DirEntry, error) {
	all, err := FS.ReadDir(name)
	if err != nil {
		return nil, err
	}
	var own []fs.DirEntry
	for _, e := range all {
		if got, ok := BlockOf(e.Name()); ok && got.Name == f.b.Name {
			own = append(own, e)
		}
	}
	return own, nil
}

// Apply migrates every block, base first. Each block takes the migrator's
// advisory lock, so the two processes of a start-first deploy never migrate
// at once. It returns how many files it applied.
func Apply(ctx context.Context, pool *db.Pool) (int, error) {
	entries, err := FS.ReadDir(".")
	if err != nil {
		return 0, err
	}
	for _, e := range entries {
		if _, ok := BlockOf(e.Name()); !ok {
			return 0, fmt.Errorf("migrations: %s is in no reserved block (AGENTS.md, \"Migrations\")", e.Name())
		}
	}
	total := 0
	for _, b := range Blocks {
		n, err := db.Migrate(ctx, pool, b.Files(), db.MigrateOptions{Table: b.Table})
		if err != nil {
			return total, fmt.Errorf("migrations: block %s: %w", b.Name, err)
		}
		total += n
	}
	return total, nil
}
