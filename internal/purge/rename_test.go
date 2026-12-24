package purge

import (
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/releaseorigin"
)

// r1 published version 1 as x-service and is y-service now; r2 took the old
// name and published version 2. Each name takes its own repository's versions.
func TestARenamedPublisherGoesByItsPresentName(t *testing.T) {
	w := start(t, FamilyWith(noGrace()))
	record := func(packageType, name, version, id string) {
		t.Helper()
		repository, slug := "x-service", project
		if err := releaseorigin.Record(w.ctx(), w.env.Deps, releaseorigin.Origin{PackageType: packageType, PackageName: name,
			Version: version, RepositoryName: &repository, ProjectSlug: &slug, RepositoryID: &id}); err != nil {
			t.Fatal(err)
		}
	}
	for version, id := range map[string]string{"2100.1.0": "r1", "2100.2.0": "r2"} {
		w.site("@contracts/x", version, "x-service")
		record("docs", "@contracts/x", version, id)
		w.mavenFile("eu.wohlben.qits", "x-golden-masters", version, ".jar", false)
		record("maven", "eu.wohlben.qits:x-golden-masters", version, id)
	}
	if err := releaseorigin.RecordRename(w.ctx(), w.env.Deps, releaseorigin.Rename{RepositoryID: "r1", Name: "y-service", At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ repository, version string }{{"x-service", "2100.2.0"}, {"y-service", "2100.1.0"}} {
		equal(t, "purged of "+c.repository, w.removed("x", `{"project":"qits","repositories":["`+c.repository+`"]}`), []string{
			"docs docs @contracts/x [" + c.version + "]",
			"maven maven eu.wohlben.qits:x-golden-masters [" + c.version + "]",
		})
	}
}
