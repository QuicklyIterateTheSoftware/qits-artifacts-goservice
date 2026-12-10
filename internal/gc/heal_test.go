package gc

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

// A BROKEN ITEM NEVER STOPS ITS TYPE (qits-3560). The store of the
// end-to-end run, with two broken items: the pom of the newest Maven
// release is gone, and the manifest of the newest image tag is not a
// manifest. Both are kept by a rule. The sweep keeps every version of the
// Maven artifact and every blob of the image, collects the rest of every
// type as usual, reports no type error, and lists both under "warnings".
// The plan lists the Maven one too: it is found by planning.
func TestASweepWorksAroundBrokenItemsAndWarns(t *testing.T) {
	env := realStore(t, testkit.Options{}, nil)
	p := publisherOf(t, env)
	for n := 1; n <= 5; n++ {
		must(t, p.generation(n))
	}
	ageEverything(t, env, 30*24*time.Hour)
	pom := filepath.Join(env.Data, "maven", "maven", filepath.FromSlash(mavenRel("lib", "2026.1.5", ".pom")))
	if err := os.Remove(pom); err != nil {
		t.Fatal(err)
	}
	manifest, config, layer, _ := digestsOf("app", "2026.1.5")
	hexed := strings.TrimPrefix(manifest, "sha256:")
	if err := os.WriteFile(filepath.Join(env.Data, "oci/docker/registry/v2/blobs/sha256", hexed[:2], hexed, "data"), []byte("not a manifest"), 0o640); err != nil {
		t.Fatal(err)
	}
	system := env.Idp.System(t)

	plan := decode[planReport](t, post(t, env, "/artifacts/api/gc/plan", system, e2ePins))
	if !plan.Executable || len(plan.Warnings) != 1 || plan.Warnings[0].Type != "maven-packages" {
		t.Fatalf("plan: executable %v, warnings %+v", plan.Executable, plan.Warnings)
	}

	sweep := decode[sweepReport](t, post(t, env, "/artifacts/api/gc/sweep", system, e2ePins))
	if sweep.Aborted != nil {
		t.Fatalf("aborted: %s", *sweep.Aborted)
	}
	for _, line := range sweep.Types {
		if line.Error != nil {
			t.Errorf("type %s refused: %s", line.Type, *line.Error)
		}
	}
	left := "2026.1.1 2026.1.4 2026.1.5"
	wantStanding(t, env, map[string]string{
		"maven": "2026.1.1 2026.1.2 2026.1.3 2026.1.4 2026.1.5", // the artifact of the broken pom, as a precaution
		"npm":   left, "sboms": left, "daemons": left, "oci": left, "go": "v0.1.0 v0.4.0 v0.5.0",
	})

	if len(sweep.Warnings) != 2 {
		t.Fatalf("warnings: %+v", sweep.Warnings)
	}
	byType := map[string]engine.Warning{}
	for _, w := range sweep.Warnings {
		byType[w.Type] = w
	}
	maven := byType["maven-packages"]
	if maven.Repository != "maven" || maven.Identity != "eu.wohlben.qits:lib:2026.1.5" ||
		!strings.HasPrefix(maven.Problem, "its pom could not be read (") || maven.Action != engine.BrokenAndKept("eu.wohlben.qits:lib") {
		t.Errorf("the maven warning: %+v", maven)
	}
	image := byType["oci-images"]
	if image.Repository != "qits" || image.Identity != "app@"+manifest ||
		!strings.HasPrefix(image.Problem, "the manifest cannot be read: ") ||
		image.Action != "kept, because the tag 2026.1.5 names it; every blob of qits/app is kept this run" {
		t.Errorf("the image warning: %+v", image)
	}
	files := volumeFiles(t, env)
	if !blobOnDisk(files, config) || !blobOnDisk(files, layer) {
		t.Error("a blob of the image with the broken manifest went")
	}
}
