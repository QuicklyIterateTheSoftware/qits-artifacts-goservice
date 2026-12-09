package gc

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/settings"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

// The orphan sweep and a publish of the same path at once: both take the
// path lock before the row, so neither waits on the other for good, and a
// publish that answers Created keeps its file.
func TestTheOrphanSweepAndAPublishOfOnePathEnd(t *testing.T) {
	env, g := start(t, testkit.Options{}, nil, func(d *app.Deps, s settings.Settings) []strategy { return nil })
	ctx := context.Background()
	rel := "maven/maven/g/a/1/a-1.jar"
	path := filepath.Join(env.Data, filepath.FromSlash(rel))
	grace := engine.GraceAt(time.Now(), time.Hour)
	for round := range 50 {
		writeOld(t, path, "old bytes")
		info, err := env.Deps.Volume.Stat(rel)
		if err != nil {
			t.Fatal(err)
		}
		temp, err := env.Deps.Volume.Stage(ctx, strings.NewReader("new bytes"), blobfs.WriteOptions{})
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		var outcome files.Outcome
		var perr, oerr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			outcome, _, perr = env.Deps.Files.Publish(ctx, temp, files.New{Path: rel, Repository: "maven"}, nil)
		}()
		go func() {
			defer wg.Done()
			var found orphansFound
			oerr = g.orphanFile(ctx, "maven", info, grace, true, &found)
		}()
		done := make(chan struct{})
		go func() { wg.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			t.Fatalf("round %d: the sweep and the publish wait on each other", round)
		}
		if perr != nil || oerr != nil {
			t.Fatalf("round %d: publish %v, sweep %v", round, perr, oerr)
		}
		if _, err := os.Stat(path); outcome == files.Created && err != nil {
			t.Fatalf("round %d: the publish answered Created and its file is gone", round)
		}
		if _, err := env.Deps.Files.Delete(ctx, rel); err != nil {
			t.Fatal(err)
		}
	}
}
