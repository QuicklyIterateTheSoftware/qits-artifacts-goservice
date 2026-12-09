package files_test

import (
	"context"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
)

// A row whose file is gone is repaired by a publish of the same bytes
// (review S3).
func TestAPublishOfTheSameBytesRestoresALostFile(t *testing.T) {
	ctx := context.Background()
	s, v := setup(t)
	f := files.New{Path: path, Repository: "maven"}
	if _, _, err := s.Publish(ctx, stage(t, v, "one"), f, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(v.Root(), filepath.FromSlash(path))); err != nil {
		t.Fatal(err)
	}
	outcome, _, err := s.Publish(ctx, stage(t, v, "one"), f, nil)
	if err != nil {
		t.Fatal(err)
	}
	if ok, _ := v.Exists(path); !ok {
		t.Fatalf("publish answered outcome %v (Same=%v) and the file is still missing", outcome, outcome == files.Same)
	}
}

// A Delete that runs while the first publish of the path is in flight (its
// row is not committed yet) never removes the file that publish stores
// (review S5).
func TestADeleteDuringAPublishKeepsItsFile(t *testing.T) {
	ctx := context.Background()
	a, v := setup(t)
	other, err := blobfs.Open(v.Root())
	if err != nil {
		t.Fatal(err)
	}
	b := &files.Files{Volume: other, DB: a.DB}
	lost := 0
	const rounds = 1500
	for i := 0; i < rounds; i++ {
		temp, err := v.Stage(ctx, strings.NewReader("bytes"), blobfs.WriteOptions{})
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		var outcome files.Outcome
		var perr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			outcome, _, perr = a.Publish(ctx, temp, files.New{Path: path, Repository: "maven"}, nil)
		}()
		go func() {
			defer wg.Done()
			time.Sleep(time.Duration(rand.Intn(1500)) * time.Microsecond)
			b.Delete(ctx, path) // one delete of a path that has no committed row yet
		}()
		wg.Wait()
		if perr != nil {
			t.Fatal(perr)
		}
		_, rowErr := a.Get(ctx, path)
		there, _ := v.Exists(path)
		if rowErr == nil && !there && outcome == files.Created {
			lost++
		}
		a.Delete(ctx, path)
	}
	if lost > 0 {
		t.Fatalf("in %d of %d rounds the publish answered Created, the row is committed and the file is gone", lost, rounds)
	}
}
