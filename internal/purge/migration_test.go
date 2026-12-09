package purge

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/contenthash"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/docs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/maven"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/npm"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/oci"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/sbom"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

// While the old Java service is the upstream, a purged artifact would come
// back from there with the next read. So the purge refuses, with the reason,
// and removes nothing. It is the one switch of the GC (gc.MigrationBlock).
func TestThePurgeRefusesWhileTheUpstreamIsOn(t *testing.T) {
	var purges atomic.Int32
	java := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/purge") {
			purges.Add(1)
		}
		http.NotFound(w, r) // the old store holds nothing
	})
	env := testkit.Start(t, testkit.Options{Java: java, Families: []app.Family{
		repositories.Family(), contenthash.Family(), docs.Family(), maven.Family(), npm.Family(), oci.Family(), sbom.Family(), FamilyWith(noGrace()),
	}})
	w := &world{t: t, env: env, labels: map[string]string{}}
	seed(w, seedOptions{})
	before := w.state()

	res, body := w.purge("x", both)
	if res.StatusCode != http.StatusServiceUnavailable || res.Header.Get("Retry-After") != "3600" ||
		!strings.Contains(body, "the purge of x did not start") || !strings.Contains(body, "QITS_ARTIFACTS_JAVA_ORIGIN=off") {
		t.Fatalf("a purge with the upstream on: %d Retry-After=%q %s", res.StatusCode, res.Header.Get("Retry-After"), body)
	}
	equal(t, "the refusal removes nothing", minus(before, w.state()), []string{})
	if purges.Load() != 0 {
		t.Errorf("the purge went to the Java service %d times", purges.Load())
	}
}
