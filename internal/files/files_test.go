package files_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const path = "maven/maven/org/example/lib/1.0/lib-1.0.jar"

func setup(t *testing.T) (*files.Files, *blobfs.Store) {
	t.Helper()
	pool := testkit.Database(t)
	if _, err := store.New(pool).EnsureRepository(context.Background(), store.EnsureRepositoryParams{Name: "maven", Type: "MAVEN_PACKAGES"}); err != nil {
		t.Fatal(err)
	}
	volume := testkit.Volume(t)
	return &files.Files{Volume: volume, DB: pool}, volume
}

func stage(t *testing.T, v *blobfs.Store, content string) *blobfs.Temp {
	t.Helper()
	temp, err := v.Stage(context.Background(), strings.NewReader(content), blobfs.WriteOptions{Hashes: []blobfs.Algorithm{blobfs.SHA1, blobfs.MD5}})
	if err != nil {
		t.Fatal(err)
	}
	return temp
}

func content(t *testing.T, s *files.Files) string {
	t.Helper()
	f, _, err := s.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	raw, _ := io.ReadAll(f)
	return string(raw)
}

func tempIsEmpty(t *testing.T, v *blobfs.Store) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(v.Root(), ".tmp"))
	if err != nil || len(entries) != 0 {
		t.Fatalf("temp files left behind: %v %v", entries, err)
	}
}

func TestPublishCreatedSameDifferent(t *testing.T) {
	ctx := context.Background()
	s, v := setup(t)
	f := files.New{Path: path, Repository: "maven", ContentType: "application/java-archive", PublishedBy: "ci-run-1", Meta: map[string]string{"git.branch.name": "main"}}

	outcome, row, err := s.Publish(ctx, stage(t, v, "one"), f, nil)
	if err != nil || outcome != files.Created {
		t.Fatalf("first publish: %v %v", outcome, err)
	}
	if row.SizeBytes != 3 || row.Sha1 == nil || row.Md5 == nil || row.Sha512 != nil || row.Source != files.SourcePublish ||
		*row.PublishedBy != "ci-run-1" || string(row.Meta) != `{"git.branch.name": "main"}` {
		t.Fatalf("row: %+v meta=%s", row, row.Meta)
	}
	stored := row.StoredAt

	// The same bytes again: success, and stored_at does not move.
	outcome, row, err = s.Publish(ctx, stage(t, v, "one"), f, nil)
	if err != nil || outcome != files.Same || row.StoredAt != stored {
		t.Fatalf("same bytes: %v %v %v", outcome, row.StoredAt, err)
	}
	// Other bytes: refused, the first content stays.
	outcome, _, err = s.Publish(ctx, stage(t, v, "two"), f, nil)
	if err != nil || outcome != files.Different {
		t.Fatalf("other bytes: %v %v", outcome, err)
	}
	if got := content(t, s); got != "one" {
		t.Fatalf("content after a refused publish: %q", got)
	}
	tempIsEmpty(t, v)
}

func TestReplaceOverwrites(t *testing.T) {
	ctx := context.Background()
	s, v := setup(t)
	f := files.New{Path: path, Repository: "maven"}
	if outcome, _, err := s.Replace(ctx, stage(t, v, "one"), f, nil); err != nil || outcome != files.Created {
		t.Fatalf("first: %v %v", outcome, err)
	}
	if outcome, _, err := s.Replace(ctx, stage(t, v, "one"), f, nil); err != nil || outcome != files.Same {
		t.Fatalf("same: %v %v", outcome, err)
	}
	outcome, row, err := s.Replace(ctx, stage(t, v, "three"), f, nil)
	if err != nil || outcome != files.Replaced || row.SizeBytes != 5 {
		t.Fatalf("replace: %v %+v %v", outcome, row, err)
	}
	if got := content(t, s); got != "three" {
		t.Fatalf("content: %q", got)
	}
	tempIsEmpty(t, v)
}

// The family's own rows are written in the same transaction: when that
// fails, there is no row and no file.
func TestAFailureInsideThePublishLeavesNothing(t *testing.T) {
	ctx := context.Background()
	s, v := setup(t)
	boom := errors.New("the family's row could not be written")
	_, _, err := s.Publish(ctx, stage(t, v, "one"), files.New{Path: path, Repository: "maven"}, func(*store.Queries) error { return boom })
	if !errors.Is(err, boom) {
		t.Fatalf("error: %v", err)
	}
	if _, err := s.Get(ctx, path); !errors.Is(err, files.ErrNotFound) {
		t.Fatalf("a row was left: %v", err)
	}
	if ok, _ := v.Exists(path); ok {
		t.Fatal("a file was left")
	}
	tempIsEmpty(t, v)
}

// A file with no row (a crash between the rename and the commit) is not
// served, and the next publish of the path replaces it.
func TestAFileWithoutARowIsNotServedAndIsReplaced(t *testing.T) {
	ctx := context.Background()
	s, v := setup(t)
	if _, err := v.Write(ctx, path, strings.NewReader("orphan"), blobfs.CreateOnly, blobfs.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Open(ctx, path); !errors.Is(err, files.ErrNotFound) {
		t.Fatalf("a file without a row was served: %v", err)
	}
	if outcome, _, err := s.Publish(ctx, stage(t, v, "real"), files.New{Path: path, Repository: "maven"}, nil); err != nil || outcome != files.Created {
		t.Fatalf("publish over the orphan: %v %v", outcome, err)
	}
	if got := content(t, s); got != "real" {
		t.Fatalf("content: %q", got)
	}
}

// Two processes publish different bytes to one path at once: exactly one
// wins, everyone else is told Different, and the file is the winner's.
func TestTwoWritersRaceForOnePath(t *testing.T) {
	ctx := context.Background()
	a, v := setup(t)
	other, err := blobfs.Open(v.Root()) // the second process's view of the volume
	if err != nil {
		t.Fatal(err)
	}
	b := &files.Files{Volume: other, DB: a.DB}
	const writers = 16
	outcomes := make([]files.Outcome, writers)
	var wg sync.WaitGroup
	for i := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, vol := a, v
			if i%2 == 1 {
				s, vol = b, other
			}
			temp, err := vol.Stage(ctx, strings.NewReader(strings.Repeat(string(rune('a'+i)), 1000)), blobfs.WriteOptions{})
			if err != nil {
				t.Error(err)
				return
			}
			outcomes[i], _, err = s.Publish(ctx, temp, files.New{Path: path, Repository: "maven"}, nil)
			if err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	winner := -1
	for i, o := range outcomes {
		switch o {
		case files.Created:
			if winner >= 0 {
				t.Fatalf("two winners: %d and %d", winner, i)
			}
			winner = i
		case files.Different:
		default:
			t.Fatalf("writer %d: outcome %v", i, o)
		}
	}
	if winner < 0 {
		t.Fatal("no writer won")
	}
	if got, want := content(t, a), strings.Repeat(string(rune('a'+winner)), 1000); got != want {
		t.Fatalf("the file is not the winner's: %.20q", got)
	}
	tempIsEmpty(t, v)
}

func TestDeleteRemovesRowAndFile(t *testing.T) {
	ctx := context.Background()
	s, v := setup(t)
	if _, _, err := s.Publish(ctx, stage(t, v, "one"), files.New{Path: path, Repository: "maven"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Touch(ctx, path); err != nil {
		t.Fatal(err)
	}
	if row, _ := s.Get(ctx, path); !row.AccessedAt.Valid {
		t.Fatal("accessed_at was not set")
	}
	if had, err := s.Delete(ctx, path); err != nil || !had {
		t.Fatalf("delete: %v %v", had, err)
	}
	if had, err := s.Delete(ctx, path); err != nil || had {
		t.Fatalf("second delete: %v %v", had, err)
	}
	if ok, _ := v.Exists(path); ok {
		t.Fatal("the file is still there")
	}
	if _, err := os.Stat(filepath.Join(v.Root(), "maven")); !os.IsNotExist(err) {
		t.Fatalf("empty parents were left: %v", err)
	}
}

func TestBadPathsAreRefused(t *testing.T) {
	ctx := context.Background()
	s, v := setup(t)
	if _, _, err := s.Publish(ctx, stage(t, v, "x"), files.New{Path: "maven/../etc/passwd", Repository: "maven"}, nil); !errors.Is(err, blobfs.ErrBadPath) {
		t.Fatalf("a traversal was accepted: %v", err)
	}
	if _, _, err := s.Open(ctx, "../x"); !errors.Is(err, files.ErrNotFound) {
		t.Fatalf("open of a bad path: %v", err)
	}
	tempIsEmpty(t, v)
	if files.Prefix("maven/maven/a_b%") != `maven/maven/a\_b\%/` {
		t.Fatalf("prefix: %q", files.Prefix("maven/maven/a_b%"))
	}
}
