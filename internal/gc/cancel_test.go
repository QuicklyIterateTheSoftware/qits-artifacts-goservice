package gc

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

// A caller that hangs up in the middle of a sweep's delete leaves no row
// without its file: the rows commit first, the files follow, and the sweep
// runs to its end (review S4).
func TestACallerGoneMidSweepLeavesNoRowWithoutAFile(t *testing.T) {
	env := realStore(t, testkit.Options{}, nil)
	p := publisherOf(t, env)
	for n := 1; n <= 3; n++ {
		must(t, p.mavenVersion("lib", fmt.Sprintf("2026.1.%d", n)))
	}
	for i := 0; i < 400; i++ {
		rel := fmt.Sprintf("eu/wohlben/qits/lib/2026.1.1/lib-2026.1.1-c%03d.jar", i)
		must(t, p.put("PUT", "/artifacts/maven/maven/"+rel, []byte(fmt.Sprintf("classifier %d", i)), "application/java-archive"))
	}
	ageEverything(t, env, 30*24*time.Hour)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	first := filepath.Join(env.Data, "maven", "maven", "eu/wohlben/qits/lib/2026.1.1/lib-2026.1.1-c000.jar")
	go func() { // the caller gives up while the delete runs
		for ctx.Err() == nil {
			if _, err := os.Stat(first); err != nil {
				cancel()
				return
			}
		}
	}()
	pins := pinsFor("ci-daemon", "2026.1.1", `{"applicationName":"app","shas":["x"]}`, `{"ecosystem":"npm","name":"other","version":"1.0.0"}`)
	req, err := http.NewRequestWithContext(ctx, "POST", env.URL+"/artifacts/api/gc/sweep", strings.NewReader(pins))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+env.Idp.System(t))
	req.Header.Set("Content-Type", "application/json")
	if res, err := http.DefaultClient.Do(req); err == nil {
		res.Body.Close()
	}
	// The sweep goes on without its caller: wait for its files to go.
	deadline := time.Now().Add(20 * time.Second)
	for {
		var withoutFile []string
		for _, path := range column(t, env, `select path from stored_file`) {
			if _, err := os.Stat(filepath.Join(env.Data, filepath.FromSlash(path))); err != nil {
				withoutFile = append(withoutFile, path)
			}
		}
		if len(withoutFile) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d rows have no file after the caller went away mid-sweep (first: %s)", len(withoutFile), withoutFile[0])
		}
		time.Sleep(100 * time.Millisecond)
	}
}
