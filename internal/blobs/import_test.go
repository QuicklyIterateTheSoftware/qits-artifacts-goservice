package blobs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
)

// nothingOf says that no file, no stored_file row and no record of a blob
// is here.
func nothingOf(t *testing.T, env *testkit.Env, id string) {
	t.Helper()
	rel := "blobs/ci-baselines/" + id[:2] + "/" + id
	if _, err := os.Stat(filepath.Join(env.Data, filepath.FromSlash(rel))); err == nil {
		t.Errorf("blob %s has a file on the volume", id[:8])
	}
	if _, err := env.Deps.Files.Get(context.Background(), rel); !errors.Is(err, files.ErrNotFound) {
		t.Errorf("blob %s has a stored_file row (%v)", id[:8], err)
	}
	records, err := List(context.Background(), env.Pool, "ci-baselines")
	if err != nil {
		t.Fatal(err)
	}
	for _, rec := range records {
		if rec.BlobID == id {
			t.Errorf("blob %s has a record", id[:8])
		}
	}
	if tmp, _ := os.ReadDir(filepath.Join(env.Data, ".tmp")); len(tmp) != 0 {
		t.Errorf("temp files left: %v", tmp)
	}
}

// Import copies one blob without a client read: its bytes and every record
// the Java list has for it.
func TestImport(t *testing.T) {
	twice, other, lying, short := png(2, 2, 5000), png(4, 4, 300), png(3, 3, 100), []byte("short:"+strings.Repeat("x", 100))
	twiceID, otherID, lyingID, shortID := sha(twice), sha(other), strings.Repeat("b", 64), strings.Repeat("c", 64)
	accessed := "2026-11-01T00:00:00Z"
	record := func(id string, size int, createdAt, path string) recordJSON {
		return recordJSON{ID: id, Repository: "ci-baselines", MediaType: "image/png", Size: int64(size), CreatedAt: createdAt,
			Metadata: map[string]string{"qits.path": path}}
	}
	java := &javaStore{
		blobs: map[string][]byte{twiceID: twice, otherID: other, lyingID: lying, shortID: short},
		records: []recordJSON{
			// Two uploads of the same bytes are two records of one blob.
			record(twiceID, len(twice), "2026-12-01T10:00:00.123456Z", "a.png"),
			record(twiceID, len(twice), "2026-12-02T10:00:00Z", "b.png"),
			record(otherID, len(other), "2026-12-03T10:00:00Z", "c.png"),
			record(lyingID, 5, "2026-11-01T10:00:00Z", "lying.png"),
			record(shortID, 5, "2026-11-02T10:00:00Z", "short.png"),
		},
	}
	java.records[1].AccessedAt = &accessed
	env := start(t, java, nil)
	ctx := context.Background()
	who := upstream.Caller{Authorization: "Bearer " + env.Idp.System(t)}

	copied, n, err := Import(ctx, env.Deps, who, "ci-baselines", twiceID)
	if err != nil || !copied || n != int64(len(twice)) {
		t.Fatalf("Import: %v %d %v, want true %d", copied, n, err, len(twice))
	}
	row, err := env.Deps.Files.Get(ctx, "blobs/ci-baselines/"+twiceID[:2]+"/"+twiceID)
	if err != nil || row.Source != files.SourceUpstream || *row.ContentType != "image/png" || row.Sha256 != twiceID {
		t.Fatalf("the copied row: %+v %v", row, err)
	}
	if got, err := os.ReadFile(filepath.Join(env.Data, "blobs", "ci-baselines", twiceID[:2], twiceID)); err != nil || string(got) != string(twice) {
		t.Errorf("the copied file: %d bytes, %v", len(got), err)
	}
	// Both records of the blob came, and no record of another blob.
	records, err := List(ctx, env.Pool, "ci-baselines")
	if err != nil || len(records) != 2 {
		t.Fatalf("the records after the import: %+v %v", records, err)
	}
	for i, wantPath := range []string{"b.png", "a.png"} { // newest first
		rec := records[i]
		if rec.BlobID != twiceID || rec.Source != SourceUpstream || rec.Meta["qits.path"] != wantPath || rec.Path == "" || rec.SizeBytes != int64(len(twice)) {
			t.Errorf("record %d: %+v", i, rec)
		}
	}
	if records[0].AccessedAt == nil || records[1].AccessedAt != nil {
		t.Errorf("the access times of the records: %v %v", records[0].AccessedAt, records[1].AccessedAt)
	}

	// The second call does nothing and asks the Java service nothing.
	gets := java.gets.Load()
	java.query.Store("not asked")
	if copied, n, err := Import(ctx, env.Deps, who, "ci-baselines", twiceID); err != nil || copied || n != 0 {
		t.Errorf("Import again: %v %d %v, want false 0 nil", copied, n, err)
	}
	if java.gets.Load() != gets || java.query.Load() != "not asked" {
		t.Errorf("the second call asked the Java service (GETs %d, list %q)", java.gets.Load()-gets, java.query.Load())
	}
	// A read is local.
	if res, out := env.Request(t, "GET", base+"ci-baselines/blobs/"+twiceID, env.Idp.Agent(t), ""); res.StatusCode != 200 || out != string(twice) || res.Header.Get(upstream.Header) != "" {
		t.Errorf("a read after the import: %d upstream=%q", res.StatusCode, res.Header.Get(upstream.Header))
	}

	// After ImportRecords an Import fetches only the bytes.
	if n, err := ImportRecords(ctx, env.Deps, who, "ci-baselines"); err != nil || n != 3 {
		t.Fatalf("ImportRecords: %d %v, want 3 new", n, err)
	}
	java.query.Store("not asked")
	if copied, n, err := Import(ctx, env.Deps, who, "ci-baselines", otherID); err != nil || !copied || n != int64(len(other)) {
		t.Errorf("Import after ImportRecords: %v %d %v", copied, n, err)
	}
	if java.query.Load() != "not asked" {
		t.Error("Import read the Java list although the records were here")
	}
	if records, _ := List(ctx, env.Pool, "ci-baselines"); len(records) != 5 {
		t.Errorf("%d records, want 5: no record twice", len(records))
	}

	// The Java service does not have it; an id that is no SHA-256; a
	// repository that holds no blobs.
	for what, call := range map[string][2]string{
		"absent":       {"ci-baselines", strings.Repeat("d", 64)},
		"no id":        {"ci-baselines", "nope"},
		"a docs store": {"docs", twiceID},
	} {
		copied, n, err := Import(ctx, env.Deps, who, call[0], call[1])
		if !errors.Is(err, upstream.ErrNotFound) || copied || n != 0 {
			t.Errorf("Import, %s: %v %d %v, want ErrNotFound", what, copied, n, err)
		}
	}
	nothingOf(t, env, strings.Repeat("d", 64))
	if _, _, err := Import(ctx, env.Deps, who, "no-such-repository", twiceID); err == nil {
		t.Error("Import into an unknown repository passed")
	}

	// The Java service is down: an error, and it is not "not found".
	java.down.Store(true)
	if copied, _, err := Import(ctx, env.Deps, who, "ci-baselines", strings.Repeat("e", 64)); err == nil || copied || errors.Is(err, upstream.ErrNotFound) {
		t.Errorf("Import with the Java service down: %v %v", copied, err)
	}
}

func TestImportUpstreamOff(t *testing.T) {
	env := start(t, nil, nil)
	id := strings.Repeat("a", 64)
	copied, n, err := Import(context.Background(), env.Deps, upstream.Caller{}, "ci-baselines", id)
	if !errors.Is(err, upstream.ErrOff) || copied || n != 0 {
		t.Errorf("Import with the upstream off: %v %d %v, want ErrOff", copied, n, err)
	}
	nothingOf(t, env, id)
}

// A broken body leaves nothing: no file, no temp file, no row, no record.
func TestImportBrokenBody(t *testing.T) {
	lying, short := png(3, 3, 100), []byte("short:"+strings.Repeat("x", 100))
	lyingID, shortID := strings.Repeat("b", 64), strings.Repeat("c", 64)
	java := &javaStore{
		blobs: map[string][]byte{lyingID: lying, shortID: short},
		records: []recordJSON{
			{ID: lyingID, Repository: "ci-baselines", MediaType: "image/png", Size: 5, CreatedAt: "2026-11-01T10:00:00Z", Metadata: map[string]string{"qits.path": "lying.png"}},
			{ID: shortID, Repository: "ci-baselines", MediaType: "image/png", Size: 5, CreatedAt: "2026-11-02T10:00:00Z", Metadata: map[string]string{"qits.path": "short.png"}},
		},
	}
	env := start(t, java, nil)
	who := upstream.Caller{Authorization: "Bearer " + env.Idp.System(t)}
	// Other bytes than the id names, and a body that ends early.
	for name, id := range map[string]string{"other bytes": lyingID, "a short body": shortID} {
		copied, _, err := Import(context.Background(), env.Deps, who, "ci-baselines", id)
		if !errors.Is(err, upstream.ErrBroken) || copied {
			t.Errorf("Import, %s: %v %v, want ErrBroken", name, copied, err)
		}
		nothingOf(t, env, id)
	}
}
