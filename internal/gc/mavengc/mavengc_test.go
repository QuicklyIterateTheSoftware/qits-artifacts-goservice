package mavengc

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/pins"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/settings"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/maven"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/sbom"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

// The adapter over a real store: the port of MavenPackagesGcAdapterTest.
// Everything is published through PUT /artifacts/maven/maven/... and
// PUT /artifacts/sboms/... with a CI-run token, behind the real gate. Each
// case names the Java test it is. The window is P0D, as shipped: a
// coordinate lives because a pin, the closure or a newest-N rule names it.

func TestMain(m *testing.M) { testkit.Main(m) }

const (
	artifactID = "qits-eventstream"
	coordinate = g + ":" + artifactID + ":"
	directory  = "eu/wohlben/qits/"
)

type fixture struct {
	*testkit.Env
	t  *testing.T
	ci string
}

func start(t *testing.T) *fixture {
	t.Helper()
	env := testkit.Start(t, testkit.Options{Families: []app.Family{repositories.Family(), maven.Family(), sbom.Family()}})
	return &fixture{Env: env, t: t, ci: env.Idp.CIRun(t)}
}

// put publishes one file through the real route.
func (f *fixture) put(url string, body []byte) {
	f.t.Helper()
	req, err := http.NewRequest("PUT", f.URL+url, bytes.NewReader(body))
	if err != nil {
		f.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+f.ci)
	if res, text := f.Do(f.t, req); res.StatusCode != 201 {
		f.t.Fatalf("PUT %s: %d %s", url, res.StatusCode, text)
	}
}

func (f *fixture) file(path string, body []byte) { f.put("/artifacts/maven/maven/"+path, body) }

func releasePath(version, extension string) string {
	return directory + artifactID + "/" + version + "/" + artifactID + "-" + version + "." + extension
}

func snapshotPath(base, timestamp, build, extension string) string {
	return directory + artifactID + "/" + base + "-SNAPSHOT/" + artifactID + "-" + base + "-" + timestamp + "-" + build + "." + extension
}

func literalSnapshotPath(base, extension string) string {
	return directory + artifactID + "/" + base + "-SNAPSHOT/" + artifactID + "-" + base + "-SNAPSHOT." + extension
}

func pomXML(body string) []byte {
	return []byte(`<?xml version="1.0"?><project xmlns="http://maven.apache.org/POM/4.0.0">` + body + "</project>")
}

// row publishes one file. A .pom path gets a real, empty pom: the closure
// parses the pom of every coordinate it reaches. The path is in the bytes,
// so no two files are the same bytes.
func (f *fixture) row(path string) {
	f.t.Helper()
	if strings.HasSuffix(path, ".pom") {
		f.file(path, pomXML("<!-- "+path+" -->"))
		return
	}
	f.file(path, []byte("bytes of "+path))
}

func (f *fixture) release(version string, extensions ...string) {
	f.t.Helper()
	for _, extension := range extensions {
		f.row(releasePath(version, extension))
	}
}

func (f *fixture) snapshot(base, timestamp, build string, extensions ...string) {
	f.t.Helper()
	for _, extension := range extensions {
		f.row(snapshotPath(base, timestamp, build, extension))
	}
}

// deploy publishes one release of any artifact of the fixture's group: a
// jar, and a pom with this body.
func (f *fixture) deploy(artifact, version, pomBody string) {
	f.t.Helper()
	stem := directory + artifact + "/" + version + "/" + artifact + "-" + version
	f.file(stem+".jar", []byte(artifact+":"+version))
	f.file(stem+".pom", pomXML("<groupId>"+g+"</groupId><artifactId>"+artifact+"</artifactId><version>"+version+"</version>"+pomBody))
}

// sbom publishes a CycloneDX document for one coordinate, naming these purls.
func (f *fixture) sbom(artifact, version string, purls ...string) {
	f.t.Helper()
	var components []string
	for _, p := range purls {
		components = append(components, `{"type":"library","purl":"`+p+`"}`)
	}
	f.put("/artifacts/sboms/maven/"+g+":"+artifact+"/-/"+version,
		[]byte(`{"bomFormat":"CycloneDX","specVersion":"1.5","metadata":{"component":{"purl":"`+purl(artifact, version)+`"}},"components":[`+strings.Join(components, ",")+`]}`))
}

// age moves every stored file 400 days back. HTTP cannot set a publish time.
func (f *fixture) age() {
	f.t.Helper()
	if _, err := f.Pool.Exec(context.Background(), "update stored_file set stored_at = now() - interval '400 days'"); err != nil {
		f.t.Fatal(err)
	}
}

// loseFile removes a file from the volume and leaves its row: bytes that
// cannot be read.
func (f *fixture) loseFile(path string) {
	f.t.Helper()
	if err := os.Remove(filepath.Join(f.Data, "maven", "maven", filepath.FromSlash(path))); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) hasRow(path string) bool {
	f.t.Helper()
	var n int
	if err := f.Pool.QueryRow(context.Background(),
		"select count(*) from stored_file s join maven_file m using (path) where s.path = $1", "maven/maven/"+path).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n == 1
}

func (f *fixture) onDisk(path string) bool {
	_, err := os.Stat(filepath.Join(f.Data, "maven", "maven", filepath.FromSlash(path)))
	return err == nil
}

// stored: the file has its row AND its bytes. gone: neither.
func (f *fixture) expect(path string, stored bool) {
	f.t.Helper()
	if row, disk := f.hasRow(path), f.onDisk(path); row != stored || disk != stored {
		f.t.Errorf("%s: row=%v on disk=%v, want both %v", path, row, disk, stored)
	}
}

func referencing(coordinates ...string) *pins.Pins {
	p := pins.None()
	for _, coordinate := range coordinates {
		p.MavenDependencies.Add(coordinate)
	}
	return p
}

// plan runs the adapter as a run does: enumerate once, ask the keeps once,
// and let the engine decide with the window P0D.
func (f *fixture) plan(p *pins.Pins) (*Adapter, engine.Plan) {
	f.t.Helper()
	ctx := context.Background()
	a := New(f.Deps, settings.Defaults("example.test"))
	candidates, err := a.Enumerate(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	pinned, err := a.PinnedBy(ctx, candidates, p)
	if err != nil {
		f.t.Fatal(err)
	}
	return a, engine.OwnPlan(a.Less, candidates, 0, time.Now(), engine.Keeps(pinned, p), nil)
}

// nothingYoung is a grace window that holds nothing.
func nothingYoung() engine.Grace { return engine.Grace{StartsAt: time.Now().Add(time.Hour)} }

func (f *fixture) apply(a *Adapter, plan engine.Plan, grace engine.Grace) engine.Applied {
	f.t.Helper()
	applied, err := a.Delete(context.Background(), plan, grace)
	if err != nil {
		f.t.Fatal(err)
	}
	return applied
}

func dead(plan engine.Plan) []string {
	out := []string{}
	for _, d := range plan.Dead {
		out = append(out, d.Identity.Identity)
	}
	slices.Sort(out)
	return out
}

func named(identities []engine.Identity) []string {
	out := []string{}
	for _, i := range identities {
		out = append(out, i.Identity)
	}
	slices.Sort(out)
	return out
}

func ruleFor(t *testing.T, plan engine.Plan, identity string) string {
	t.Helper()
	for _, kept := range plan.Kept {
		if kept.Identity == identity {
			return kept.Rule
		}
	}
	t.Errorf("%s is not kept: dead %v", identity, dead(plan))
	return ""
}

func equal(t *testing.T, what string, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s:\n got %v\nwant %v", what, got, want)
	}
}

func is(t *testing.T, what, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("%s:\n got %q\nwant %q", what, got, want)
	}
}

// extensionJar is a jar with a Quarkus extension descriptor that names the
// deployment artifact.
func extensionJar(t *testing.T, deploymentArtifact string) []byte {
	var out bytes.Buffer
	jar := zip.NewWriter(&out)
	for _, entry := range [][2]string{
		{"META-INF/MANIFEST.MF", "Manifest-Version: 1.0\n"},
		{"eu/wohlben/qits/eventstream/QitsEvent.class", deploymentArtifact},
		{ExtensionDescriptor, "deployment-artifact=" + deploymentArtifact + "\n"},
	} {
		w, err := jar.Create(entry[0])
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(entry[1]))
	}
	if err := jar.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func TestAdapter(t *testing.T) {
	cases := []struct {
		name string
		run  func(t *testing.T, f *fixture)
	}{
		{"anOldReleaseNothingReferencesIsCondemnedAndTheNewestTwoAreKeptByTheBelt", func(t *testing.T, f *fixture) {
			// Six releases, nothing pinned, no document and no pom names
			// any of them: the newest two stay, the four below go, every
			// file of each.
			for _, version := range []string{"1.0.0", "1.1.0", "2.0.0", "2.1.0", "3.0.0", "3.1.0"} {
				f.release(version, "jar", "pom")
			}
			f.age()
			a, plan := f.plan(pins.None())
			applied := f.apply(a, plan, nothingYoung())
			equal(t, "dead", dead(plan), []string{coordinate + "1.0.0", coordinate + "1.1.0", coordinate + "2.0.0", coordinate + "2.1.0"})
			is(t, "3.0.0", ruleFor(t, plan, coordinate+"3.0.0"), engine.KeptRelease)
			is(t, "3.1.0", ruleFor(t, plan, coordinate+"3.1.0"), engine.KeptRelease)
			if len(applied.Deleted) != 4 || len(applied.Freed) != 8 || len(applied.Errors) != 0 {
				t.Errorf("applied %+v", applied)
			}
			f.expect(releasePath("1.0.0", "jar"), false)
			f.expect(releasePath("1.0.0", "pom"), false)
			f.expect(releasePath("3.0.0", "pom"), true)
			f.expect(releasePath("3.0.0", "jar"), true)
		}},
		{"theBeltCountsByMavensOwnVersionOrderRatherThanLexically", func(t *testing.T, f *fixture) {
			// 1.0.10 is above 1.0.9, which a string compare gets backwards.
			for _, version := range []string{"1.0.10", "1.0.9", "1.0.2"} {
				f.release(version, "pom")
			}
			a, plan := f.plan(pins.None())
			equal(t, "dead", dead(plan), []string{coordinate + "1.0.2"})
			candidates, _ := a.Enumerate(context.Background())
			slices.SortFunc(candidates, func(x, y engine.Candidate) int {
				if a.Less(x, y) {
					return -1
				}
				return 1
			})
			var order []string
			for _, c := range candidates {
				order = append(order, c.Identity)
			}
			equal(t, "oldest first", order, []string{coordinate + "1.0.2", coordinate + "1.0.9", coordinate + "1.0.10"})
		}},
		{"aVersionSomeRepositorysPomStillReferencesIsKeptUnderThePinItIsNamedBy", func(t *testing.T, f *fixture) {
			// The consumer that has not bumped: some main still builds
			// against 1.0.0. The pin is the identity, letter for letter.
			for _, version := range []string{"1.0.0", "1.1.0", "2.0.0", "3.0.0"} {
				f.release(version, "jar", "pom")
			}
			_, referenced := f.plan(referencing(coordinate + "1.0.0"))
			is(t, "1.0.0", ruleFor(t, referenced, coordinate+"1.0.0"), pins.ByManifest)
			equal(t, "dead", dead(referenced), []string{coordinate + "1.1.0"})

			// The pin reaches a snapshot too: a superseded timestamped set
			// a manifest names stays, its unpinned neighbour goes.
			f.snapshot("1.2.0", "20260601.101010", "1", "pom")
			f.snapshot("1.2.0", "20260701.202020", "2", "pom")
			f.snapshot("1.2.0", "20260802.123456", "3", "pom")
			pinnedSnapshot := coordinate + "1.2.0-20260601.101010-1"
			_, pinned := f.plan(referencing(pinnedSnapshot))
			is(t, "the pinned snapshot", ruleFor(t, pinned, pinnedSnapshot), pins.ByManifest)
			if !slices.Contains(dead(pinned), coordinate+"1.2.0-20260701.202020-2") {
				t.Errorf("the unpinned superseded set still goes: %v", dead(pinned))
			}
		}},
		{"aVersionNamedOnlyInAKeptCoordinatesSbomIsKeptAndItsPomDependenciesAreNotRead", func(t *testing.T, f *fixture) {
			// qits-consumer's only release is one of the newest two, and
			// its SBOM names 1.0.0. The pom beside that SBOM names 0.9.0
			// and is NOT followed.
			for _, version := range []string{"0.9.0", "1.0.0", "2.0.0", "3.0.0"} {
				f.release(version, "pom")
			}
			f.deploy("qits-consumer", "1.0.0", "<dependencies>"+dependency(artifactID, "0.9.0", "")+"</dependencies>")
			f.sbom("qits-consumer", "1.0.0", purl(artifactID, "1.0.0"))
			_, plan := f.plan(pins.None())
			is(t, "1.0.0", ruleFor(t, plan, coordinate+"1.0.0"), NamedBySBOM+g+":qits-consumer:1.0.0")
			equal(t, "dead", dead(plan), []string{coordinate + "0.9.0"})
		}},
		{"theParentPomOfAKeptCoordinateIsKeptEvenBesideAnSbom", func(t *testing.T, f *fixture) {
			events := g + ":qits-githost-events:2026.910.103045"
			f.deploy("qits-githost-events", "2026.910.103045", parent("qits-githost", "2026.910.103045"))
			f.sbom("qits-githost-events", "2026.910.103045")
			for _, version := range []string{"2026.901.1", "2026.910.103045", "2026.920.1", "2026.930.1"} {
				f.deploy("qits-githost", version, "")
			}
			_, plan := f.plan(referencing(events))
			is(t, "the pinned child", ruleFor(t, plan, events), pins.ByManifest)
			is(t, "its parent", ruleFor(t, plan, g+":qits-githost:2026.910.103045"), ParentOf+events)
			equal(t, "dead", dead(plan), []string{g + ":qits-githost:2026.901.1"})
		}},
		{"anImportScopedBomOfAKeptCoordinateIsKept", func(t *testing.T, f *fixture) {
			f.deploy("qits-app", "1.0.0", "<dependencyManagement><dependencies>"+dependency("qits-bom", "1.0.0", "import")+"</dependencies></dependencyManagement>")
			for _, version := range []string{"0.9.0", "1.0.0", "2.0.0", "3.0.0"} {
				f.deploy("qits-bom", version, "")
			}
			_, plan := f.plan(pins.None())
			is(t, "the BOM", ruleFor(t, plan, g+":qits-bom:1.0.0"), ImportedBy+g+":qits-app:1.0.0")
			equal(t, "dead", dead(plan), []string{g + ":qits-bom:0.9.0"})
		}},
		{"aCoordinateWithNoSbomKeepsItsPomDependenciesButNotItsTestScopedOnes", func(t *testing.T, f *fixture) {
			f.deploy("qits-app", "1.0.0", "<dependencies>"+dependency("qits-lib", "1.0.0", "")+dependency("qits-testkit", "1.0.0", "test")+"</dependencies>")
			for _, version := range []string{"1.0.0", "2.0.0", "3.0.0"} {
				f.deploy("qits-lib", version, "")
				f.deploy("qits-testkit", version, "")
			}
			_, plan := f.plan(pins.None())
			is(t, "the dependency", ruleFor(t, plan, g+":qits-lib:1.0.0"), DependencyOf+g+":qits-app:1.0.0"+WhichHasNoSBOM)
			equal(t, "dead", dead(plan), []string{g + ":qits-testkit:1.0.0"})
		}},
		{"theClosureRunsToAFixpointAcrossTwoHops", func(t *testing.T, f *fixture) {
			// A pinned app's SBOM names lib:1.0.0; lib has no SBOM, so its
			// pom is read, and names deep:1.0.0.
			app := g + ":qits-app:1.0.0"
			f.deploy("qits-app", "1.0.0", "")
			f.sbom("qits-app", "1.0.0", purl("qits-lib", "1.0.0"))
			for _, version := range []string{"1.0.0", "2.0.0", "3.0.0"} {
				f.deploy("qits-lib", version, "<dependencies>"+dependency("qits-deep", version, "")+"</dependencies>")
			}
			for _, version := range []string{"0.5.0", "1.0.0", "2.0.0", "3.0.0"} {
				f.deploy("qits-deep", version, "")
			}
			_, plan := f.plan(referencing(app))
			is(t, "lib", ruleFor(t, plan, g+":qits-lib:1.0.0"), NamedBySBOM+app)
			is(t, "deep", ruleFor(t, plan, g+":qits-deep:1.0.0"), DependencyOf+g+":qits-lib:1.0.0"+WhichHasNoSBOM)
			equal(t, "dead", dead(plan), []string{g + ":qits-deep:0.5.0"})
		}},
		{"aPomThatIsNotXmlIsADeadEndAndEverythingElseIsStillCollected", func(t *testing.T, f *fixture) {
			// The probe whose pom is the byte "x". It is the only release
			// of its artifact, so the newest-two rule keeps it, with the
			// note on its line, and the run collects as it would.
			for _, version := range []string{"1.0.0", "2.0.0", "3.0.0"} {
				f.release(version, "pom")
			}
			f.file(directory+"qits-probe/1/qits-probe-1.pom", []byte("x"))
			_, plan := f.plan(pins.None())
			equal(t, "dead", dead(plan), []string{coordinate + "1.0.0"})
			is(t, "the probe", ruleFor(t, plan, g+":qits-probe:1"), engine.KeptRelease+"; "+NotXML)
			is(t, "3.0.0", ruleFor(t, plan, coordinate+"3.0.0"), engine.KeptRelease)
		}},
		{"aKeptPomWhoseBytesCannotBeReadCondemnsNothingMavenThatRun", func(t *testing.T, f *fixture) {
			// Fail closed: the newest release's pom has a row and no bytes.
			// It may name an old qits-lib that nothing else keeps, so
			// nothing maven dies, every line names the coordinate and why,
			// and the adapter warns.
			for _, version := range []string{"1.0.0", "2.0.0", "3.0.0", "3.1.0"} {
				f.release(version, "pom")
			}
			f.loseFile(releasePath("3.1.0", "pom"))
			f.snapshot("4.0.0", "20260601.101010", "1", "pom")
			f.snapshot("4.0.0", "20260802.123456", "2", "pom")
			for _, version := range []string{"1.0.0", "2.0.0", "3.0.0"} {
				f.deploy("qits-lib", version, "")
			}
			a, plan := f.plan(pins.None())
			equal(t, "dead", dead(plan), []string{})
			rule := ruleFor(t, plan, coordinate+"1.0.0")
			if !strings.HasPrefix(rule, "maven collects nothing this run: the keep closure could not be completed at "+coordinate+"3.1.0 — its pom could not be read (") ||
				!strings.HasSuffix(rule, "). A partial closure is never a deletion, so every maven identity is kept") {
				t.Errorf("rule %q", rule)
			}
			is(t, "the other artifact's old release", ruleFor(t, plan, g+":qits-lib:1.0.0"), rule)
			is(t, "a superseded snapshot set", ruleFor(t, plan, coordinate+"4.0.0-20260601.101010-1"), rule)
			is(t, "the newest snapshot set", ruleFor(t, plan, coordinate+"4.0.0-20260802.123456-2"), KeptResolvableSnapshot)
			warnings := a.Warnings()
			if len(warnings) != 1 {
				t.Fatalf("warnings %+v", warnings)
			}
			w := warnings[0]
			if w.Type != "maven-packages" || w.Repository != "maven" || w.Identity != coordinate+"3.1.0" ||
				!strings.HasPrefix(w.Problem, "its pom could not be read (") || w.Action != engine.KeptWholeType("maven-packages") {
				t.Errorf("warning %+v", w)
			}
			if probed := a.Probe(context.Background(), plan.Dead); len(probed) != 0 {
				t.Errorf("probed %+v", probed)
			}
		}},
		{"anUnkeptPomWhoseBytesCannotBeReadIsCollectedAsDeadWithAWarning", func(t *testing.T, f *fixture) {
			// No rule keeps 1.0.0, so the walk never reaches it: it dies
			// whole, and the probe names it.
			for _, version := range []string{"1.0.0", "2.0.0", "3.0.0"} {
				f.release(version, "pom", "jar")
			}
			f.loseFile(releasePath("1.0.0", "pom"))
			a, plan := f.plan(pins.None())
			equal(t, "dead", dead(plan), []string{coordinate + "1.0.0"})
			if len(a.Warnings()) != 0 {
				t.Errorf("warnings %+v", a.Warnings())
			}
			probed := a.Probe(context.Background(), plan.Dead)
			if len(probed) != 1 || probed[0].Identity != coordinate+"1.0.0" || probed[0].Repository != "maven" ||
				!strings.HasPrefix(probed[0].Problem, "its pom could not be read (") || probed[0].Action != engine.CollectedBroken {
				t.Errorf("probed %+v", probed)
			}
			applied := f.apply(a, plan, nothingYoung())
			equal(t, "deleted", named(applied.Deleted), []string{coordinate + "1.0.0"})
			f.expect(releasePath("1.0.0", "jar"), false)
		}},
		{"theDeploymentArtifactAKeptExtensionJarNamesIsKeptAndAnUnkeptOnesGoesWithIt", func(t *testing.T, f *fixture) {
			// qits-2800, with real files and a real jar: only the runtime
			// jar's descriptor names the deployment artifact.
			for _, version := range []string{"0.9.0", "1.0.0", "2.0.0", "3.0.0"} {
				f.release(version, "pom")
				f.file(releasePath(version, "jar"), extensionJar(t, g+"\\:qits-eventstream-deployment\\:"+version))
				f.deploy("qits-eventstream-deployment", version, "")
			}
			_, plan := f.plan(referencing(coordinate + "1.0.0"))
			deployment := g + ":qits-eventstream-deployment:"
			is(t, "of the pinned", ruleFor(t, plan, deployment+"1.0.0"), DeploymentOf+coordinate+"1.0.0")
			is(t, "of a newest", ruleFor(t, plan, deployment+"3.0.0"), DeploymentOf+coordinate+"3.0.0")
			equal(t, "dead", dead(plan), []string{deployment + "0.9.0", coordinate + "0.9.0"})
		}},
		{"aKeptJarWhoseBytesCannotBeReadCondemnsNothingMavenThatRun", func(t *testing.T, f *fixture) {
			for _, version := range []string{"1.0.0", "2.0.0", "3.0.0"} {
				f.release(version, "pom")
			}
			f.release("3.0.0", "jar")
			f.loseFile(releasePath("3.0.0", "jar"))
			a, plan := f.plan(pins.None())
			equal(t, "dead", dead(plan), []string{})
			if rule := ruleFor(t, plan, coordinate+"1.0.0"); !strings.HasPrefix(rule, "maven collects nothing this run: the keep closure could not be completed at "+coordinate+"3.0.0 — its jar could not be read for META-INF/quarkus-extension.properties (") {
				t.Errorf("rule %q", rule)
			}
			if w := a.Warnings(); len(w) != 1 || !strings.HasPrefix(w[0].Problem, "its jar could not be read for META-INF/quarkus-extension.properties (") {
				t.Errorf("warnings %+v", w)
			}
		}},
		{"aRowWhosePathThisLayoutCannotReadIsNeverCollected", func(t *testing.T, f *fixture) {
			// A publish refuses such a path, so the row is written here:
			// it stands for a file copied from the Java service.
			ctx := context.Background()
			sum := sha256.Sum256([]byte("old"))
			if _, err := f.Pool.Exec(ctx, "insert into stored_file (path, repository, size_bytes, sha256, stored_at) values ($1, 'maven', 3, $2, now() - interval '400 days')",
				"maven/maven/eu/wohlben/maven-metadata.xml", hex.EncodeToString(sum[:])); err != nil {
				t.Fatal(err)
			}
			if _, err := f.Pool.Exec(ctx, "insert into maven_file (path, repository, rel_path, file) values ($1, 'maven', 'eu/wohlben/maven-metadata.xml', 'maven-metadata.xml')",
				"maven/maven/eu/wohlben/maven-metadata.xml"); err != nil {
				t.Fatal(err)
			}
			f.release("1.0.0", "jar", "pom")
			_, plan := f.plan(pins.None())
			equal(t, "dead", dead(plan), []string{})
			is(t, "the path", ruleFor(t, plan, "eu/wohlben/maven-metadata.xml"), KeptUnreadablePath)
		}},
		{"theNewestTimestampedSnapshotSetIsAlwaysKeptSoAResolverNeverResolvesToADeletedFile", func(t *testing.T, f *fixture) {
			// The newest set is what the derived maven-metadata.xml sends
			// a resolver to. After the delete every file of it is there.
			f.snapshot("1.0.1", "20260601.101010", "1", "jar", "pom")
			f.snapshot("1.0.1", "20260701.202020", "2", "jar")
			f.snapshot("1.0.1", "20260802.123456", "3", "jar", "pom")
			f.age()
			newest := coordinate + "1.0.1-20260802.123456-3"
			a, plan := f.plan(pins.None())
			applied := f.apply(a, plan, nothingYoung())
			equal(t, "dead", dead(plan), []string{coordinate + "1.0.1-20260601.101010-1", coordinate + "1.0.1-20260701.202020-2"})
			equal(t, "kept", named(plan.Kept), []string{newest})
			is(t, "the newest set", ruleFor(t, plan, newest), KeptResolvableSnapshot)
			if len(applied.Deleted) != 2 {
				t.Errorf("applied %+v", applied)
			}
			f.expect(snapshotPath("1.0.1", "20260802.123456", "3", "jar"), true)
			f.expect(snapshotPath("1.0.1", "20260802.123456", "3", "pom"), true)
			f.expect(snapshotPath("1.0.1", "20260601.101010", "1", "jar"), false)
			f.expect(snapshotPath("1.0.1", "20260601.101010", "1", "pom"), false)
			// And the derived document still resolves.
			res, body := f.Request(t, "GET", "/artifacts/maven/maven/"+directory+artifactID+"/1.0.1-SNAPSHOT/maven-metadata.xml", f.Idp.Agent(t), "")
			if res.StatusCode != 200 || !strings.Contains(body, "<value>1.0.1-20260802.123456-3</value>") || strings.Contains(body, "20260601") {
				t.Errorf("metadata: %d %s", res.StatusCode, body)
			}
		}},
		{"twoDeploysInsideOneSecondAreRankedByBuildNumberAsANumber", func(t *testing.T, f *fixture) {
			// Build 10 sorts before build 9 as text.
			f.snapshot("1.0.1", "20260802.123456", "9", "jar")
			f.snapshot("1.0.1", "20260802.123456", "10", "jar", "pom")
			_, plan := f.plan(pins.None())
			equal(t, "dead", dead(plan), []string{coordinate + "1.0.1-20260802.123456-9"})
			is(t, "build 10", ruleFor(t, plan, coordinate+"1.0.1-20260802.123456-10"), KeptResolvableSnapshot)
		}},
		{"aLiteralSnapshotSetIsTheNewestDeployableSetOnlyWhenTheLineHasNoTimestampedDeploys", func(t *testing.T, f *fixture) {
			f.row(literalSnapshotPath("1.0.2", "jar"))
			f.row(literalSnapshotPath("1.0.2", "pom"))
			f.row(literalSnapshotPath("1.0.3", "jar"))
			f.snapshot("1.0.3", "20260802.123456", "1", "jar", "pom")
			_, plan := f.plan(pins.None())
			is(t, "the only set of its line", ruleFor(t, plan, coordinate+"1.0.2-SNAPSHOT"), KeptResolvableSnapshot)
			is(t, "the timestamped set", ruleFor(t, plan, coordinate+"1.0.3-20260802.123456-1"), KeptResolvableSnapshot)
			equal(t, "dead", dead(plan), []string{coordinate + "1.0.3-SNAPSHOT"})
		}},
		{"aSnapshotLineAndItsArtifactsReleasesNeverCollideInTheOneGroupField", func(t *testing.T, f *fixture) {
			f.release("1.0.0", "jar", "pom")
			f.release("1.1.0", "jar", "pom")
			f.snapshot("1.2.0", "20260601.101010", "1", "jar")
			f.snapshot("1.2.0", "20260701.202020", "2", "jar")
			f.snapshot("1.2.0", "20260802.123456", "3", "jar", "pom")
			_, plan := f.plan(pins.None())
			equal(t, "dead", dead(plan), []string{coordinate + "1.2.0-20260601.101010-1", coordinate + "1.2.0-20260701.202020-2"})
			is(t, "1.0.0", ruleFor(t, plan, coordinate+"1.0.0"), engine.KeptRelease)
			is(t, "1.1.0", ruleFor(t, plan, coordinate+"1.1.0"), engine.KeptRelease)
			is(t, "the snapshot line", ruleFor(t, plan, coordinate+"1.2.0-20260802.123456-3"), KeptResolvableSnapshot)
		}},
		{"oneFileInsideTheGraceWindowWithholdsTheWholeCoordinateEveryRowIntact", func(t *testing.T, f *fixture) {
			// Deleting the old files of a version and leaving the young one
			// would make the half version this type exists to prevent.
			f.snapshot("1.0.1", "20260601.101010", "1", "jar")
			f.snapshot("1.0.1", "20260802.123456", "3", "jar", "pom")
			f.age()
			f.snapshot("1.0.1", "20260601.101010", "1", "pom") // published now: young
			a, plan := f.plan(pins.None())
			applied := f.apply(a, plan, engine.GraceAt(time.Now(), settings.DefaultGrace))
			equal(t, "deleted", named(applied.Deleted), []string{})
			equal(t, "withheld", named(applied.Withheld), []string{coordinate + "1.0.1-20260601.101010-1"})
			if len(applied.Freed) != 0 || len(applied.Errors) != 0 {
				t.Errorf("applied %+v", applied)
			}
			f.expect(snapshotPath("1.0.1", "20260601.101010", "1", "jar"), true)
			f.expect(snapshotPath("1.0.1", "20260601.101010", "1", "pom"), true)
		}},
		{"aCoordinateIsRemovedWholeOrNotAtAllWhenOneOfItsFilesCannotBeCollected", func(t *testing.T, f *fixture) {
			// The store moves between the adapter's read and its delete:
			// the pom's row goes. The delete of the coordinate is one
			// transaction, so the jar, first in path order, is not deleted
			// either.
			f.snapshot("1.0.1", "20260601.101010", "1", "jar", "pom")
			f.snapshot("1.0.1", "20260802.123456", "3", "jar", "pom")
			f.age()
			a, plan := f.plan(pins.None())
			equal(t, "dead", dead(plan), []string{coordinate + "1.0.1-20260601.101010-1"})
			pom := snapshotPath("1.0.1", "20260601.101010", "1", "pom")
			a.beforeDelete = func(repository string, paths []string) {
				if _, err := f.Pool.Exec(context.Background(), "delete from stored_file where path = $1", "maven/maven/"+pom); err != nil {
					t.Fatal(err)
				}
			}
			applied := f.apply(a, plan, nothingYoung())
			equal(t, "deleted", named(applied.Deleted), []string{})
			equal(t, "errors", applied.Errors, []string{coordinate + "1.0.1-20260601.101010-1: no such maven path " + pom +
				" to collect — the store moved since the plan was computed — the coordinate was left whole, every file of it still a row"})
			if len(applied.Freed) != 0 {
				t.Errorf("freed %v", applied.Freed)
			}
			f.expect(snapshotPath("1.0.1", "20260601.101010", "1", "jar"), true)
			f.expect(snapshotPath("1.0.1", "20260802.123456", "3", "jar"), true)
		}},
		{"aStoreWithNoMavenRepositoryIsAnEmptyPlanRatherThanAFailure", func(t *testing.T, f *fixture) {
			// Here the repository is always seeded; it holds nothing.
			a, plan := f.plan(pins.None())
			if a.Type() != repositories.MavenPackages || len(plan.Dead) != 0 || len(plan.Kept) != 0 || len(plan.Retained) != 0 {
				t.Errorf("plan %+v", plan)
			}
			if applied := f.apply(a, plan, nothingYoung()); len(applied.Deleted)+len(applied.Withheld)+len(applied.Errors) != 0 {
				t.Errorf("applied %+v", applied)
			}
		}},
		{"againstTheSubstratesOwnFixtureNothingDiesAndTheRetainedSetIsTheCensusSet", func(t *testing.T, f *fixture) {
			// One release, a jar and its pom: ONE identity, two files.
			f.file(releasePath("1.0.0", "jar"), bytes.Repeat([]byte{8}, 60))
			f.file(releasePath("1.0.0", "pom"), []byte("<project/>"+strings.Repeat("\n", 20)))
			f.age()
			_, plan := f.plan(pins.None())
			equal(t, "dead", dead(plan), []string{})
			equal(t, "kept", named(plan.Kept), []string{coordinate + "1.0.0"})
			if plan.Kept[0].Repository != "maven" {
				t.Errorf("repository %q", plan.Kept[0].Repository)
			}
			_, jar := plan.Retained["file:maven/maven/"+releasePath("1.0.0", "jar")]
			_, pom := plan.Retained["file:maven/maven/"+releasePath("1.0.0", "pom")]
			if !jar || !pom || len(plan.Retained) != 2 {
				t.Errorf("retained %v", plan.Retained)
			}
			if figures := plan.Figures("", nil); len(figures.Sweepable) != 0 {
				t.Errorf("sweepable %v", figures.Sweepable)
			}
		}},
		{"aCollectedCoordinateTakesItsContentHashRowWithItAndAKeptOneKeepsIts", func(t *testing.T, f *fixture) {
			// A publish records a content hash for a release pom only, so
			// the rows of the snapshot sets are written here. The case is
			// the step from the dead identity to the ledger's key.
			f.snapshot("1.0.1", "20260601.101010", "1", "pom")
			f.snapshot("1.0.1", "20260802.123456", "3", "pom")
			f.release("1.0.0", "pom")
			f.age()
			ctx := context.Background()
			name := g + ":" + artifactID
			for version, letter := range map[string]string{"1.0.1-20260601.101010-1": "a", "1.0.1-20260802.123456-3": "b", "1.0.0": "c"} {
				if _, err := f.Pool.Exec(ctx, "insert into contenthash_entry (repository, ecosystem, package_name, version, value) values ('maven', 'maven', $1, $2, $3)",
					name, version, "v1:sha256:"+strings.Repeat(letter, 64)); err != nil {
					t.Fatal(err)
				}
			}
			a, plan := f.plan(pins.None())
			applied := f.apply(a, plan, nothingYoung())
			equal(t, "deleted", named(applied.Deleted), []string{coordinate + "1.0.1-20260601.101010-1"})
			for version, want := range map[string]bool{"1.0.1-20260601.101010-1": false, "1.0.1-20260802.123456-3": true, "1.0.0": true} {
				if _, found, err := maven.ContentHash(ctx, f.Pool, "maven", name, version); err != nil || found != want {
					t.Errorf("content hash of %s: found=%v, want %v (%v)", version, found, want, err)
				}
			}
		}},
		{"aDeadCoordinateIsDeletedWholeByTheFirstRunThatFindsIt", func(t *testing.T, f *fixture) {
			// qits-1732: a coordinate nothing keeps, past the grace window,
			// goes whole on the run that finds it dead. The window here is
			// the real one, six hours.
			for _, version := range []string{"1.0.0", "2.0.0", "3.0.0"} {
				f.release(version, "jar", "pom")
			}
			f.age()
			a, plan := f.plan(pins.None())
			applied := f.apply(a, plan, engine.GraceAt(time.Now(), settings.DefaultGrace))
			equal(t, "deleted", named(applied.Deleted), []string{coordinate + "1.0.0"})
			equal(t, "withheld", named(applied.Withheld), []string{})
			if len(applied.Freed) != 2 || applied.Freed[0].Key != "file:maven/maven/"+releasePath("1.0.0", "jar") {
				t.Errorf("freed %+v", applied.Freed)
			}
			f.expect(releasePath("1.0.0", "jar"), false)
			f.expect(releasePath("1.0.0", "pom"), false)
			f.expect(releasePath("2.0.0", "jar"), true)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { tc.run(t, start(t)) })
	}
}

// What the Java suite has no case for, or cannot have.
func TestAdapterBeyondJava(t *testing.T) {
	t.Run("an identity that vanished between plan and delete is one error line", func(t *testing.T) {
		f := start(t)
		for _, version := range []string{"1.0.0", "1.1.0", "2.0.0", "3.0.0"} {
			f.release(version, "jar", "pom")
		}
		f.age()
		a, plan := f.plan(pins.None())
		equal(t, "dead", dead(plan), []string{coordinate + "1.0.0", coordinate + "1.1.0"})
		// Another process deletes 1.0.0 whole before this one does.
		if err := maven.DeleteFiles(context.Background(), f.Deps, "maven", []string{releasePath("1.0.0", "jar"), releasePath("1.0.0", "pom")}, nil); err != nil {
			t.Fatal(err)
		}
		applied := f.apply(a, plan, nothingYoung())
		equal(t, "errors", applied.Errors, []string{coordinate + "1.0.0: no such coordinate — the store moved since planning"})
		equal(t, "deleted", named(applied.Deleted), []string{coordinate + "1.1.0"})
		if applied.AlreadyGone != 1 {
			t.Errorf("already gone %d", applied.AlreadyGone)
		}
		f.expect(releasePath("1.1.0", "pom"), false)
		f.expect(releasePath("2.0.0", "pom"), true)
	})
	t.Run("a file that joined a dead coordinate after the plan makes it young, and it stays whole", func(t *testing.T) {
		f := start(t)
		for _, version := range []string{"1.0.0", "2.0.0", "3.0.0"} {
			f.release(version, "jar", "pom")
		}
		f.age()
		a, plan := f.plan(pins.None())
		f.file(directory+artifactID+"/1.0.0/"+artifactID+"-1.0.0-sources.jar", []byte("sources"))
		applied := f.apply(a, plan, engine.GraceAt(time.Now(), settings.DefaultGrace))
		equal(t, "withheld", named(applied.Withheld), []string{coordinate + "1.0.0"})
		f.expect(releasePath("1.0.0", "jar"), true)
		f.expect(releasePath("1.0.0", "pom"), true)
	})
	t.Run("a young release nothing names is dead in the plan and withheld by the sweep", func(t *testing.T) {
		f := start(t)
		for _, version := range []string{"1.0.0", "2.0.0", "3.0.0"} {
			f.release(version, "jar", "pom")
		}
		a, plan := f.plan(pins.None())
		equal(t, "dead", dead(plan), []string{coordinate + "1.0.0"})
		applied := f.apply(a, plan, engine.GraceAt(time.Now(), settings.DefaultGrace))
		equal(t, "withheld", named(applied.Withheld), []string{coordinate + "1.0.0"})
		f.expect(releasePath("1.0.0", "jar"), true)
	})
	t.Run("only repositories of the Maven type are read", func(t *testing.T) {
		f := start(t)
		f.release("1.0.0", "pom")
		// A leftover Maven file row under a repository of another type.
		ctx := context.Background()
		sum := sha256.Sum256([]byte("x"))
		path := "maven/npm/" + releasePath("9.0.0", "pom")
		if _, err := f.Pool.Exec(ctx, "insert into stored_file (path, repository, size_bytes, sha256) values ($1, 'npm', 1, $2)", path, hex.EncodeToString(sum[:])); err != nil {
			t.Fatal(err)
		}
		if _, err := f.Pool.Exec(ctx, "insert into maven_file (path, repository, rel_path, group_id, artifact_id, version, file) values ($1, 'npm', $2, $3, $4, '9.0.0', $5)",
			path, releasePath("9.0.0", "pom"), g, artifactID, artifactID+"-9.0.0.pom"); err != nil {
			t.Fatal(err)
		}
		_, plan := f.plan(pins.None())
		equal(t, "kept", named(plan.Kept), []string{coordinate + "1.0.0"})
	})
	t.Run("an identity and its files as the engine gets them", func(t *testing.T) {
		f := start(t)
		f.release("1.0.0", "jar", "pom")
		f.snapshot("1.0.1", "20260802.123456", "3", "jar")
		f.row(snapshotPath("1.0.1", "20260802.123456", "3-sources", "jar"))
		f.row(literalSnapshotPath("1.0.1", "jar"))
		f.age()
		// A read moves the access time of one file; the coordinate's last
		// access is the newest of its files.
		f.Request(t, "GET", "/artifacts/maven/maven/"+releasePath("1.0.0", "pom"), f.Idp.Agent(t), "")
		candidates, err := New(f.Deps, settings.Defaults("example.test")).Enumerate(context.Background())
		if err != nil || len(candidates) != 3 {
			t.Fatalf("%d candidates, %v", len(candidates), err)
		}
		by := map[string]engine.Candidate{}
		for _, c := range candidates {
			by[c.Identity] = c
		}
		release, stamped, literal := by[coordinate+"1.0.0"], by[coordinate+"1.0.1-20260802.123456-3"], by[coordinate+"1.0.1-SNAPSHOT"]
		if !release.Released || release.Group != "maven/"+g+":"+artifactID || len(release.Blobs) != 2 || release.Repository != "maven" {
			t.Errorf("release %+v", release)
		}
		if time.Since(release.LastAccessAt) > time.Hour || time.Since(release.StampedAt) < 399*24*time.Hour {
			t.Errorf("release: last access %v, stamp %v", release.LastAccessAt, release.StampedAt)
		}
		if stamped.Released || stamped.Group != "maven/"+g+":"+artifactID+":1.0.1-SNAPSHOT" || len(stamped.Blobs) != 2 {
			t.Errorf("the timestamped set with its classifier file %+v", stamped)
		}
		if literal.Released || literal.Group != stamped.Group || len(literal.Blobs) != 1 || literal.LastAccessAt.IsZero() {
			t.Errorf("literal %+v", literal)
		}
		sum := sha256.Sum256([]byte("bytes of " + releasePath("1.0.0", "jar")))
		if b := release.Blobs[0]; b.Key != "file:maven/maven/"+releasePath("1.0.0", "jar") || b.ID != hex.EncodeToString(sum[:]) || b.Size != int64(len("bytes of "+releasePath("1.0.0", "jar"))) || b.StoredAt.IsZero() {
			t.Errorf("blob %+v", b)
		}
	})
	t.Run("a jar that is not a zip names nothing; a zip cut short keeps everything", func(t *testing.T) {
		f := start(t)
		for _, version := range []string{"1.0.0", "2.0.0", "3.0.0"} {
			f.release(version, "jar", "pom") // "bytes of ...": not a zip
		}
		_, plan := f.plan(pins.None())
		equal(t, "dead", dead(plan), []string{coordinate + "1.0.0"})

		whole := extensionJar(t, g+"\\:x\\:1")
		f.file(directory+"cut/1/cut-1.jar", whole[:len(whole)-30])
		f.file(directory+"cut/1/cut-1.pom", pomXML(""))
		a, plan := f.plan(pins.None())
		equal(t, "dead", dead(plan), []string{})
		if w := a.Warnings(); len(w) != 1 || w[0].Identity != g+":cut:1" || !strings.HasPrefix(w[0].Problem, "its jar could not be read for META-INF/quarkus-extension.properties (") {
			t.Errorf("warnings %+v", w)
		}
	})
	t.Run("a version the Java order fails on refuses the type", func(t *testing.T) {
		f := start(t)
		f.release("1.0.0", "pom")
		f.release("99999999999999999999.0", "pom")
		a := New(f.Deps, settings.Defaults("example.test"))
		candidates, err := a.Enumerate(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.PinnedBy(context.Background(), candidates, pins.None()); err == nil || !strings.Contains(err.Error(), "does not fit 64 bits") {
			t.Errorf("error %v", err)
		}
	})
	t.Run("a pinned digest keeps the coordinate that holds those bytes", func(t *testing.T) {
		f := start(t)
		for _, version := range []string{"1.0.0", "2.0.0", "3.0.0"} {
			f.release(version, "jar", "pom")
		}
		sum := sha256.Sum256([]byte("bytes of " + releasePath("1.0.0", "jar")))
		p := pins.None()
		p.Blobs.Add(hex.EncodeToString(sum[:]))
		_, plan := f.plan(p)
		equal(t, "dead", dead(plan), []string{})
		is(t, "1.0.0", ruleFor(t, plan, coordinate+"1.0.0"), pins.ByCI)
	})
}

func TestSnapshotOrder(t *testing.T) {
	// Oldest first.
	order := []string{
		"g:a:1.0-SNAPSHOT",
		"g:a:1.0-20260601.101010-2",
		"g:a:1.0-20260802.123456-9",
		"g:a:1.0-20260802.123456-10",
	}
	for i := range order {
		for j := range order {
			got := moreRecentSnapshot(order[i], order[j])
			if (i < j && got >= 0) || (i > j && got <= 0) || (i == j && got != 0) {
				t.Errorf("%s against %s: %d", order[i], order[j], got)
			}
		}
	}
}

func TestStrategyAndNote(t *testing.T) {
	if Strategy != "MavenPackagesGcStrategy" || !strings.HasPrefix(Note, "maven-packages keeps a release while something kept still needs it: ") ||
		!strings.HasSuffix(Note, "each broken coordinate is listed under warnings, also one that nothing keeps and that is collected. See MavenPackagesGcAdapter.") {
		t.Error(Strategy, Note)
	}
	var _ engine.Adapter = New(nil, settings.Settings{})
	var _ engine.Warner = New(nil, settings.Settings{})
	var _ engine.Prober = New(nil, settings.Settings{})
}
