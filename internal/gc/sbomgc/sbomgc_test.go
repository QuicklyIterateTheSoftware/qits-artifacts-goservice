package sbomgc_test

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/daemons"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/pins"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/sbomgc"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/settings"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gomod"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/maven"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/npm"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/oci"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/sbom"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const (
	repo = "sboms"
	// A Maven coordinate: one value with groupId, a colon and artifactId.
	mavenName = "eu.wohlben.qits:qits-eventstream"
	// A scoped npm name: an "@" at the front and a "/" in the middle.
	npmName    = "@qits/ui-components"
	dockerName = "qits/qits-artifacts"
	daemonName = "qits-ci-daemon"
	goName     = "qits-eventstream-golib/outbox"
)

var (
	shaA = strings.Repeat("a", 40)
	shaB = strings.Repeat("b", 40)
	shaC = strings.Repeat("c", 40)
)

// fixture is the service with the SBOM family and every artifact family
// the keep rule reads, and the adapter of one run.
type fixture struct {
	t   *testing.T
	env *testkit.Env
	ci  string
	s   settings.Settings
	a   *sbomgc.Adapter
}

func start(t *testing.T) *fixture {
	t.Helper()
	env := testkit.Start(t, testkit.Options{Families: []app.Family{
		repositories.Family(), sbom.Family(), maven.Family(), npm.Family(), daemons.Family(), gomod.Family(), oci.Family(),
	}})
	s := settings.Defaults(env.Deps.Config.Domain)
	if s.GoModulePrefix == "" {
		t.Fatal("the test configuration has no domain, so no Go module prefix")
	}
	return &fixture{t: t, env: env, ci: env.Idp.CIRun(t), s: s, a: sbomgc.New(env.Deps, s)}
}

// send makes one request as a CI run and fails the test unless the status
// is the wanted one. headers are name, value pairs.
func (f *fixture) send(want int, method, path string, body []byte, headers ...string) *http.Response {
	f.t.Helper()
	req, err := http.NewRequest(method, f.env.URL+path, bytes.NewReader(body))
	if err != nil {
		f.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+f.ci)
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	res, out := f.env.Do(f.t, req)
	if res.StatusCode != want {
		f.t.Fatalf("%s %s: %d %s, want %d", method, path, res.StatusCode, out, want)
	}
	return res
}

// document publishes one SBOM through the real route, then sets its publish
// time and the age of its file with SQL: no route can publish in the past.
func (f *fixture) document(packageType, name, version string, daysAgo int) {
	f.t.Helper()
	body := `{"bomFormat":"CycloneDX","specVersion":"1.6","version":1,"note":"` + packageType + " " + name + " " + version + `"}`
	f.send(201, "PUT", sbom.Mount+"/"+packageType+"/"+name+"/-/"+version, []byte(body))
	f.age(packageType, name, version, daysAgo)
}

func (f *fixture) age(packageType, name, version string, daysAgo int) {
	f.t.Helper()
	at := time.Now().Add(-time.Duration(daysAgo) * 24 * time.Hour)
	f.exec(`UPDATE sbom_document SET created_at = $1 WHERE repository = $2 AND package_type = $3 AND package_name = $4 AND version = $5`, at, repo, packageType, name, version)
	f.exec(`UPDATE stored_file SET stored_at = $1 WHERE path = (SELECT path FROM sbom_document WHERE repository = $2 AND package_type = $3 AND package_name = $4 AND version = $5)`, at, repo, packageType, name, version)
}

// four publishes the four documents of the presence cases: the newest two
// hold the newest-2 places, the third is kept only while its artifact is
// stored, the fourth has no artifact.
func (f *fixture) four(packageType, name string) {
	f.t.Helper()
	f.document(packageType, name, "2026.501.5", 500)
	f.document(packageType, name, "2026.601.10", 400)
	f.document(packageType, name, "2026.701.20", 300)
	f.document(packageType, name, "2026.801.30", 200)
}

// The artifacts, each through its family's real publish route.

func (f *fixture) mavenFile(relPath string) {
	f.t.Helper()
	f.send(201, "PUT", maven.Mount+"/maven/"+relPath, []byte("bytes of "+relPath))
}

func (f *fixture) npmVersion(name, version string) {
	f.t.Helper()
	manifest := `{"name":"` + name + `","version":"` + version + `","description":"a test package","license":"MIT"}`
	var packed bytes.Buffer
	zw := gzip.NewWriter(&packed)
	tw := tar.NewWriter(zw)
	_ = tw.WriteHeader(&tar.Header{Name: "package/package.json", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(manifest))})
	_, _ = tw.Write([]byte(manifest))
	_ = tw.Close()
	_ = zw.Close()
	tarball := packed.Bytes()
	shasum, integrity := sha1.Sum(tarball), sha512.Sum512(tarball)
	doc := `{"_id":"` + name + `","name":"` + name + `","dist-tags":{"latest":"` + version + `"},"versions":{"` + version + `":` +
		manifest[:len(manifest)-1] + `,"_id":"` + name + "@" + version + `","dist":{"shasum":"` + hex.EncodeToString(shasum[:]) +
		`","integrity":"sha512-` + base64.StdEncoding.EncodeToString(integrity[:]) + `"}}},"access":"public","_attachments":{"` +
		name + "-" + version + `.tgz":{"content_type":"application/octet-stream","data":"` + base64.StdEncoding.EncodeToString(tarball) +
		`","length":` + fmt.Sprint(len(tarball)) + `}}}`
	f.send(201, "PUT", npm.Mount+"/npm/"+strings.Replace(name, "/", "%2f", 1), []byte(doc), "Content-Type", "application/json")
}

func (f *fixture) daemon(name, version string) {
	f.t.Helper()
	f.send(201, "PUT", daemons.Mount+"/"+name+"/"+version, []byte("binary of "+name+" "+version))
}

func (f *fixture) goModule(module, version string) {
	f.t.Helper()
	mod := "module " + module + "\n\ngo 1.24\n"
	var zipped bytes.Buffer
	z := zip.NewWriter(&zipped)
	for _, e := range [][2]string{{"go.mod", mod}, {"hello.go", "package hello\n"}} {
		w, err := z.Create(module + "@" + version + "/" + e[0])
		if err != nil {
			f.t.Fatal(err)
		}
		_, _ = w.Write([]byte(e[1]))
	}
	if err := z.Close(); err != nil {
		f.t.Fatal(err)
	}
	at := gomod.Mount + "/go/" + gomod.Escape(module) + "/@v/" + gomod.Escape(version)
	f.send(201, "PUT", at+".mod", []byte(mod))
	f.send(201, "PUT", at+".zip", zipped.Bytes())
}

// image pushes a one-layer-less image as a client does: the config blob,
// then the manifest under the tag. name is <repository>/<image>.
func (f *fixture) image(name, tag string) {
	f.t.Helper()
	config := []byte(`{"architecture":"amd64","os":"linux","note":"` + name + ":" + tag + `"}`)
	digest := func(b []byte) string { sum := sha256.Sum256(b); return "sha256:" + hex.EncodeToString(sum[:]) }
	res := f.send(202, "POST", "/v2/"+name+"/blobs/uploads/", nil)
	res = f.send(202, "PATCH", res.Header.Get("Location"), config, "Content-Type", "application/octet-stream")
	f.send(201, "PUT", res.Header.Get("Location")+"&digest="+digest(config), nil)
	const mediaType = "application/vnd.oci.image.manifest.v1+json"
	manifest := fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":%q,"size":%d},"layers":[]}`,
		mediaType, digest(config), len(config))
	f.send(201, "PUT", "/v2/"+name+"/manifests/"+tag, []byte(manifest), "Content-Type", mediaType)
}

func (f *fixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.env.Pool.Exec(context.Background(), sql, args...); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) enumerate() []engine.Candidate {
	f.t.Helper()
	candidates, err := f.a.Enumerate(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	return candidates
}

// plan is what the GC does for the type: enumerate, the type's keeps with
// the digest floor, the one rule. The window is zero, as shipped.
func (f *fixture) plan(p *pins.Pins) engine.Plan {
	f.t.Helper()
	candidates := f.enumerate()
	pinned, err := f.a.PinnedBy(context.Background(), candidates, p)
	if err != nil {
		f.t.Fatal(err)
	}
	return engine.OwnPlan(f.a.Less, candidates, 0, time.Now(), engine.Keeps(pinned, p), nil)
}

func (f *fixture) delete(plan engine.Plan, grace engine.Grace) engine.Applied {
	f.t.Helper()
	applied, err := f.a.Delete(context.Background(), plan, grace)
	if err != nil {
		f.t.Fatal(err)
	}
	return applied
}

// stored reports what is left of a document: its row, its file row, its
// file on the volume.
func (f *fixture) stored(packageType, name, version string) (row, fileRow, onDisk bool) {
	f.t.Helper()
	path := "sboms/" + repo + "/" + packageType + "/" + name + "/-/" + version + ".cdx.json"
	var rows, fileRows int
	ctx := context.Background()
	if err := f.env.Pool.QueryRow(ctx, `SELECT count(*) FROM sbom_document WHERE repository = $1 AND package_type = $2 AND package_name = $3 AND version = $4`,
		repo, packageType, name, version).Scan(&rows); err != nil {
		f.t.Fatal(err)
	}
	if err := f.env.Pool.QueryRow(ctx, `SELECT count(*) FROM stored_file WHERE path = $1`, path).Scan(&fileRows); err != nil {
		f.t.Fatal(err)
	}
	_, err := os.Stat(filepath.Join(f.env.Data, filepath.FromSlash(path)))
	return rows == 1, fileRows == 1, err == nil
}

func (f *fixture) wantGone(packageType, name, version string) {
	f.t.Helper()
	if row, fileRow, onDisk := f.stored(packageType, name, version); row || fileRow || onDisk {
		f.t.Errorf("%s/%s@%s is not gone: row %v, file row %v, on disk %v", packageType, name, version, row, fileRow, onDisk)
	}
}

func (f *fixture) wantThere(packageType, name, version string) {
	f.t.Helper()
	if row, fileRow, onDisk := f.stored(packageType, name, version); !row || !fileRow || !onDisk {
		f.t.Errorf("%s/%s@%s is not whole: row %v, file row %v, on disk %v", packageType, name, version, row, fileRow, onDisk)
	}
}

// nothingYoung is a grace window that holds nothing (Graces.nothingYoung).
func nothingYoung() engine.Grace { return engine.Grace{StartsAt: time.Now().Add(time.Hour)} }

func deadOf(plan engine.Plan) []string {
	out := make([]string, 0, len(plan.Dead))
	for _, d := range plan.Dead {
		out = append(out, d.Identity.Identity)
	}
	return out
}

func named(list []engine.Identity) []string {
	out := make([]string, 0, len(list))
	for _, i := range list {
		out = append(out, i.Identity)
	}
	return out
}

func ruleFor(t *testing.T, kept []engine.Identity, identity string) string {
	t.Helper()
	for _, k := range kept {
		if k.Identity == identity {
			return k.Rule
		}
	}
	t.Errorf("not kept at all: %s", identity)
	return ""
}

func same(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestWireNames(t *testing.T) {
	if sbomgc.Strategy != "SbomGcStrategy" || sbomgc.Note != "" {
		t.Errorf("the wire names moved: %q %q", sbomgc.Strategy, sbomgc.Note)
	}
	const sentence = "the artifact this bill of materials describes is still in this store — a document lives as long as its release does, so a consumer of a kept jar, tarball, image or binary can always read what is in it"
	if sbomgc.KeptArtifactPresent != sentence {
		t.Errorf("the keep sentence moved: %q", sbomgc.KeptArtifactPresent)
	}
}

// SbomGcAdapterTest.aGoVersionReadsBackAsTheCalverItWasPublishedFrom.
func TestCalverOf(t *testing.T) {
	for goVersion, want := range map[string]string{
		"v0.20261204.81632":      "2026.1204.81632",
		"v0.20260906.1":          "2026.906.1",
		"v0.20260101.0":          "2026.101.0",
		"v1.2.3":                 "",
		"v0.20261204.81632-rc.1": "",
		"0.20261204.81632":       "",
		"v0.2026124.1":           "",
		"":                       "",
	} {
		got, ok := sbomgc.CalverOf(goVersion)
		if got != want || ok != (want != "") {
			t.Errorf("CalverOf(%q) = %q %v, want %q", goVersion, got, ok, want)
		}
	}
}

// SbomGcAdapterTest.anIdentityIsTheReleaseCoordinateAndTheVersionIsWhatFollowsTheLastAt:
// names of the awkward shapes; the last "@" starts the version in all of
// them, and only a calver document is a release.
func TestCandidates(t *testing.T) {
	f := start(t)
	f.document("maven", mavenName, "2026.801.30", 10)
	f.document("maven", mavenName, shaA, 10)
	f.document("npm", npmName, "2026.801.30", 10)
	f.document("docker", dockerName, "2026.801.30", 10)
	read := time.Now().Add(-time.Hour)
	f.exec(`UPDATE sbom_document SET accessed_at = $1 WHERE package_type = 'docker'`, read)

	candidates := f.enumerate()
	by := map[string]engine.Candidate{}
	var got []string
	for _, c := range candidates {
		by[c.Identity] = c
		got = append(got, c.Identity)
	}
	sort.Strings(got)
	want := []string{
		"docker/" + dockerName + "@2026.801.30",
		"maven/" + mavenName + "@2026.801.30",
		"maven/" + mavenName + "@" + shaA,
		"npm/" + npmName + "@2026.801.30",
	}
	if !same(got, want) {
		t.Fatalf("identities: %v, want %v", got, want)
	}
	if c := by["npm/"+npmName+"@2026.801.30"]; c.Group != repo+"/npm/"+npmName || c.Repository != repo {
		t.Errorf("the group is the package: %+v", c)
	}
	if !by["maven/"+mavenName+"@2026.801.30"].Released {
		t.Error("a calver version is a release")
	}
	if by["maven/"+mavenName+"@"+shaA].Released {
		t.Error("a sha version is not a release")
	}
	published := time.Now().Add(-10 * 24 * time.Hour)
	near := func(a, b time.Time) bool { return a.Sub(b).Abs() < time.Minute }
	if c := by["npm/"+npmName+"@2026.801.30"]; !near(c.LastAccessAt, published) || !near(c.StampedAt, published) {
		t.Errorf("an unread document: %+v", c)
	}
	if c := by["docker/"+dockerName+"@2026.801.30"]; !near(c.LastAccessAt, read) || !near(c.StampedAt, published) {
		t.Errorf("a read document: %+v", c)
	}
	// One blob: the document's file.
	c := by["npm/"+npmName+"@2026.801.30"]
	if len(c.Blobs) != 1 {
		t.Fatalf("blobs: %+v", c.Blobs)
	}
	b := c.Blobs[0]
	info, err := os.Stat(filepath.Join(f.env.Data, filepath.FromSlash(strings.TrimPrefix(b.Key, "file:"))))
	if err != nil || info.Size() != b.Size || len(b.ID) != 64 || !near(b.StoredAt, published) ||
		b.Key != "file:sboms/sboms/npm/@qits/ui-components/-/2026.801.30.cdx.json" {
		t.Errorf("blob %+v: file %v %v", b, info, err)
	}
}

// The order is the docs type's: calver above anything else, calver by
// numbers, the rest by last read, ties by identity.
func TestLess(t *testing.T) {
	a := sbomgc.New(nil, settings.Settings{})
	at := time.Now()
	c := func(identity string, last time.Time) engine.Candidate {
		return engine.Candidate{Repository: repo, Identity: identity, LastAccessAt: last}
	}
	for _, o := range []struct {
		name        string
		left, right engine.Candidate
	}{
		{"a sha is older than any calver", c("npm/x@"+shaA, at), c("npm/x@2026.1.1", at.Add(-time.Hour))},
		{"calver by numbers, not by text", c("npm/x@2026.9.10", at), c("npm/x@2026.101.10", at)},
		{"the last part is a number", c("npm/x@2026.801.9", at), c("npm/x@2026.801.10", at)},
		{"a part longer than an integer", c("npm/x@2026.1.99999999999999999999", at), c("npm/x@2026.1.100000000000000000000", at)},
		{"two shas: by last read, not by text", c("npm/x@"+shaB, at.Add(-time.Hour)), c("npm/x@"+shaA, at)},
		{"two shas read at the same time: by identity", c("npm/x@"+shaA, at), c("npm/x@"+shaB, at)},
		{"a scoped name: the version is after the last @", c("npm/@q/x@2026.1.1", at), c("npm/@q/x@2026.1.2", at)},
	} {
		if !a.Less(o.left, o.right) || a.Less(o.right, o.left) {
			t.Errorf("%s: %s is not older than %s", o.name, o.left.Identity, o.right.Identity)
		}
	}
}

// TestPlans ports the plan cases of SbomGcAdapterTest.
func TestPlans(t *testing.T) {
	for _, c := range []struct {
		name  string
		setup func(f *fixture)
		dead  []string
		// kept: identity -> rule, for the identities the case is about.
		kept map[string]string
	}{
		{
			// theBeltKeepsTheLastTwoReleasedDocumentsOfEveryPackage: the newest
			// two calver documents of a package stay, the third goes; a quiet
			// package keeps its one release; a sha document has no keep.
			name: "the newest two released documents of every package stay",
			setup: func(f *fixture) {
				f.document("maven", mavenName, "2026.601.10", 400)
				f.document("maven", mavenName, "2026.701.20", 300)
				f.document("maven", mavenName, "2026.801.30", 200)
				f.document("maven", mavenName, shaB, 300)
				f.document("npm", npmName, "2026.601.10", 400)
			},
			dead: []string{"maven/" + mavenName + "@2026.601.10", "maven/" + mavenName + "@" + shaB},
			kept: map[string]string{
				"maven/" + mavenName + "@2026.701.20": engine.KeptRelease,
				"maven/" + mavenName + "@2026.801.30": engine.KeptRelease,
				"npm/" + npmName + "@2026.601.10":     engine.KeptRelease,
			},
		},
		{
			// aReleasedDocumentIsKeptWhileItsMavenCoordinateIsStillStored
			// (qits-739). A sibling artifact holds the version the dead
			// document names: presence is per coordinate.
			name: "a released document stays while its Maven coordinate is stored",
			setup: func(f *fixture) {
				f.mavenFile("eu/wohlben/qits/qits-eventstream/2026.601.10/qits-eventstream-2026.601.10.jar")
				f.mavenFile("eu/wohlben/qits/qits-eventstream-x/2026.501.5/qits-eventstream-x-2026.501.5.jar")
				f.four("maven", mavenName)
			},
			dead: []string{"maven/" + mavenName + "@2026.501.5"},
			kept: map[string]string{
				"maven/" + mavenName + "@2026.601.10": sbomgc.KeptArtifactPresent,
				"maven/" + mavenName + "@2026.701.20": engine.KeptRelease,
				"maven/" + mavenName + "@2026.801.30": engine.KeptRelease,
			},
		},
		{
			// Not in Java's suite, from its rule: the Maven version is the
			// version directory, so a timestamped snapshot file answers for
			// 1.0-SNAPSHOT only, and that is no calver document anyway.
			name: "the Maven version is the version directory",
			setup: func(f *fixture) {
				f.mavenFile("eu/wohlben/qits/qits-eventstream/2026.601.10-SNAPSHOT/qits-eventstream-2026.601.10-20260601.101010-1.jar")
				f.four("maven", mavenName)
			},
			dead: []string{"maven/" + mavenName + "@2026.501.5", "maven/" + mavenName + "@2026.601.10"},
			kept: map[string]string{"maven/" + mavenName + "@2026.701.20": engine.KeptRelease},
		},
		{
			// aReleasedDocumentIsKeptWhileItsNpmVersionIsStillStored. The
			// version under another name does not answer for ours.
			name: "a released document stays while its npm version is stored",
			setup: func(f *fixture) {
				f.npmVersion(npmName, "2026.601.10")
				f.npmVersion("@qits/other", "2026.501.5")
				f.four("npm", npmName)
			},
			dead: []string{"npm/" + npmName + "@2026.501.5"},
			kept: map[string]string{"npm/" + npmName + "@2026.601.10": sbomgc.KeptArtifactPresent},
		},
		{
			// aReleasedDocumentIsKeptWhileItsImageTagOrDaemonVersionIsStillStored:
			// docker names <repository>/<image> and the tag is the version;
			// daemon names the daemon.
			name: "a released document stays while its image tag or daemon version is stored",
			setup: func(f *fixture) {
				f.image(dockerName, "2026.601.10")
				f.daemon(daemonName, "2026.601.10")
				f.four("docker", dockerName)
				f.four("daemon", daemonName)
			},
			dead: []string{"daemon/" + daemonName + "@2026.501.5", "docker/" + dockerName + "@2026.501.5"},
			kept: map[string]string{
				"docker/" + dockerName + "@2026.601.10": sbomgc.KeptArtifactPresent,
				"daemon/" + daemonName + "@2026.601.10": sbomgc.KeptArtifactPresent,
			},
		},
		{
			// Not in Java's suite, from its rule: a docker name whose first
			// part is no OCI repository, or that has one part only, has
			// nothing present.
			name: "a docker name outside the OCI repositories has nothing present",
			setup: func(f *fixture) {
				f.image(dockerName, "2026.601.10")
				f.four("docker", "maven/qits-artifacts")
				f.four("docker", "qits-artifacts")
			},
			dead: []string{
				"docker/maven/qits-artifacts@2026.501.5", "docker/maven/qits-artifacts@2026.601.10",
				"docker/qits-artifacts@2026.501.5", "docker/qits-artifacts@2026.601.10",
			},
			kept: map[string]string{"docker/qits-artifacts@2026.701.20": engine.KeptRelease},
		},
		{
			// aReleasedGoDocumentIsKeptWhileItsModuleVersionIsStillStored
			// (qits-3164): go names the module below the platform prefix; the
			// module version is the calver in its Go spelling.
			name: "a released Go document stays while its module version is stored",
			setup: func(f *fixture) {
				f.goModule(f.s.GoModulePrefix+"/"+goName, "v0.20260601.10")
				f.four("go", goName)
			},
			dead: []string{"go/" + goName + "@2026.501.5"},
			kept: map[string]string{"go/" + goName + "@2026.601.10": sbomgc.KeptArtifactPresent},
		},
		{
			// aShaDocumentIsNotKeptByItsArtifact: only a calver document is a
			// release's bill of materials. (Java uses an npm row; the npm
			// route takes no sha as a version, so this is a daemon.)
			name: "a sha document is not kept by its artifact",
			setup: func(f *fixture) {
				f.daemon(daemonName, shaC)
				f.document("daemon", daemonName, shaC, 300)
			},
			dead: []string{"daemon/" + daemonName + "@" + shaC},
			kept: map[string]string{},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := start(t)
			c.setup(f)
			plan := f.plan(pins.None())
			if got := deadOf(plan); !same(got, c.dead) {
				t.Errorf("dead: %v, want %v", got, c.dead)
			}
			for _, d := range plan.Dead {
				if d.Rule != "superseded and unaccessed for longer than P0D" {
					t.Errorf("the rule of dead %s: %q", d.Identity.Identity, d.Rule)
				}
			}
			for identity, rule := range c.kept {
				if got := ruleFor(t, plan.Kept, identity); got != rule {
					t.Errorf("the rule of %s: %q, want %q", identity, got, rule)
				}
			}
		})
	}
}

// Without the module prefix no Go module can be named: nothing is present.
func TestNoGoModulePrefix(t *testing.T) {
	f := start(t)
	f.goModule(f.s.GoModulePrefix+"/"+goName, "v0.20260601.10")
	f.four("go", goName)
	s := f.s
	s.GoModulePrefix = ""
	f.a = sbomgc.New(f.env.Deps, s)
	want := []string{"go/" + goName + "@2026.501.5", "go/" + goName + "@2026.601.10"}
	if got := deadOf(f.plan(pins.None())); !same(got, want) {
		t.Errorf("dead: %v, want %v", got, want)
	}
}

// The delete cases of SbomGcAdapterTest. Each starts with three documents of
// one npm package; the oldest is dead.
func TestDelete(t *testing.T) {
	doomed := "npm/" + npmName + "@2026.601.10"
	for _, c := range []struct {
		name string
		// between runs after the plan, before the delete.
		between  func(f *fixture)
		grace    func() engine.Grace
		deleted  []string
		withheld []string
		errors   []string
		gone     int
		left     bool
	}{
		{
			// aCollectedDocumentGoesThroughTheCollectionDoorAndNoOtherWay
			name: "a dead document is deleted through the SBOM API", grace: nothingYoung,
			deleted: []string{doomed},
		},
		{
			// aDeadDocumentIsDeletedByTheFirstRunThatFindsIt (qits-1732): past
			// the real grace window, it goes on the run that finds it dead.
			name:    "a dead document past the real grace window goes on the first run",
			grace:   func() engine.Grace { return engine.GraceAt(time.Now(), settings.DefaultGrace) },
			deleted: []string{doomed},
		},
		{
			// aDocumentWhoseBlobIsStillInsideTheGraceWindowIsWithheldWhole
			name: "a document whose file is young is withheld",
			between: func(f *fixture) {
				f.exec(`UPDATE stored_file SET stored_at = now() WHERE path = (SELECT path FROM sbom_document WHERE version = '2026.601.10')`)
			},
			grace:    func() engine.Grace { return engine.GraceAt(time.Now(), settings.DefaultGrace) },
			withheld: []string{doomed}, left: true,
		},
		{
			// qits-1732: the row's own stamp is a clock too.
			name: "a document whose row is young is withheld",
			between: func(f *fixture) {
				f.exec(`UPDATE sbom_document SET created_at = now() WHERE version = '2026.601.10'`)
			},
			grace:    func() engine.Grace { return engine.GraceAt(time.Now(), settings.DefaultGrace) },
			withheld: []string{doomed}, left: true,
		},
		{
			// aRowThatVanishedBetweenThePlanAndTheSweepIsAnErrorLineRatherThanAThrow
			name: "a document that vanished since the plan is one error line",
			between: func(f *fixture) {
				if there, err := sbom.Delete(context.Background(), f.env.Deps, "npm", npmName, "2026.601.10"); err != nil || !there {
					f.t.Fatalf("sbom.Delete: %v %v", there, err)
				}
			},
			grace:  nothingYoung,
			errors: []string{doomed + ": no such sbom row — the store moved since planning"}, gone: 1,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := start(t)
			f.document("npm", npmName, "2026.601.10", 400)
			f.document("npm", npmName, "2026.701.20", 300)
			f.document("npm", npmName, "2026.801.30", 200)
			plan := f.plan(pins.None())
			if got := deadOf(plan); !same(got, []string{doomed}) {
				t.Fatalf("dead: %v", got)
			}
			if c.between != nil {
				c.between(f)
			}
			applied := f.delete(plan, c.grace())
			if !same(named(applied.Deleted), c.deleted) || !same(named(applied.Withheld), c.withheld) || !same(applied.Errors, c.errors) || applied.AlreadyGone != c.gone {
				t.Errorf("applied: %+v", applied)
			}
			if len(applied.Freed) != len(c.deleted) {
				t.Errorf("freed: %+v", applied.Freed)
			}
			if c.left {
				f.wantThere("npm", npmName, "2026.601.10")
			} else {
				f.wantGone("npm", npmName, "2026.601.10")
			}
			f.wantThere("npm", npmName, "2026.701.20")
			f.wantThere("npm", npmName, "2026.801.30")
		})
	}
}

// A plan line no adapter made, or of a repository the SBOM API does not
// serve, is one error line each; the rest of the plan is still done.
func TestDeleteGoesOnAfterABadLine(t *testing.T) {
	f := start(t)
	f.document("npm", npmName, "2026.601.10", 400)
	f.document("npm", npmName, "2026.701.20", 300)
	f.document("npm", npmName, "2026.801.30", 200)
	plan := f.plan(pins.None())
	bad := []engine.Dead{
		{Identity: engine.Identity{Repository: repo, Identity: "no-slash@1"}},
		{Identity: engine.Identity{Repository: "other-sboms", Identity: "npm/" + npmName + "@2026.701.20"}},
	}
	plan.Dead = append(bad, plan.Dead...)
	applied := f.delete(plan, nothingYoung())
	if got := named(applied.Deleted); !same(got, []string{"npm/" + npmName + "@2026.601.10"}) {
		t.Errorf("deleted: %v", got)
	}
	want := []string{
		"no-slash@1: not an sbom identity (<type>/<name>@<version>)",
		"npm/" + npmName + "@2026.701.20: the sbom store deletes only in the repository 'sboms', not in 'other-sboms'",
	}
	if !same(applied.Errors, want) {
		t.Errorf("errors: %q, want %q", applied.Errors, want)
	}
	f.wantThere("npm", npmName, "2026.701.20")
}

// SbomGcAdapterTest.theRetainedSetIsTheSurvivingDocumentsBlobsInTheCensusVocabulary:
// with nothing dead, the retained set is the files of the documents.
func TestTheRetainedSet(t *testing.T) {
	f := start(t)
	f.document("npm", npmName, "2026.801.30", 10)
	f.document("maven", mavenName, "2026.801.30", 10)
	plan := f.plan(pins.None())
	if len(plan.Dead) != 0 {
		t.Errorf("dead: %v", deadOf(plan))
	}
	var got []string
	for key := range plan.Retained {
		got = append(got, key)
	}
	sort.Strings(got)
	want := []string{
		"file:sboms/sboms/maven/" + mavenName + "/-/2026.801.30.cdx.json",
		"file:sboms/sboms/npm/" + npmName + "/-/2026.801.30.cdx.json",
	}
	if !same(got, want) {
		t.Errorf("retained: %v, want %v", got, want)
	}
	if f.a.Type() != repositories.SBOMs {
		t.Errorf("type: %v", f.a.Type())
	}
}

// End to end: the artifacts and their documents through the real routes, a
// plan with pins, a delete, then the rows and the volume.
func TestEndToEnd(t *testing.T) {
	f := start(t)
	ctx := context.Background()
	// One stored artifact of each kind, at 2026.601.10.
	f.mavenFile("eu/wohlben/qits/qits-eventstream/2026.601.10/qits-eventstream-2026.601.10.pom")
	f.npmVersion(npmName, "2026.601.10")
	f.daemon(daemonName, "2026.601.10")
	f.image(dockerName, "2026.601.10")
	f.goModule(f.s.GoModulePrefix+"/"+goName, "v0.20260601.10")
	described := [][2]string{{"maven", mavenName}, {"npm", npmName}, {"daemon", daemonName}, {"docker", dockerName}, {"go", goName}}
	for _, d := range described {
		f.four(d[0], d[1])
	}
	// A working document, and one whose bytes a digest pin names.
	f.document("npm", npmName, shaA, 100)
	f.document("npm", npmName, shaB, 100)
	var pinned string
	for _, c := range f.enumerate() {
		if c.Identity == "npm/"+npmName+"@"+shaB {
			pinned = c.Blobs[0].ID
		}
	}
	p := pins.None()
	p.Blobs.Add(pinned)
	// A coordinate pin names an artifact, never its document.
	p.NpmDependencies.Add(npmName + "@2026.501.5")

	candidates := f.enumerate()
	keeps, err := f.a.PinnedBy(ctx, candidates, p)
	if err != nil {
		t.Fatal(err)
	}
	plan := engine.OwnPlan(f.a.Less, candidates, 0, time.Now(), engine.Keeps(keeps, p), nil)
	wantDead := []string{
		"daemon/" + daemonName + "@2026.501.5", "docker/" + dockerName + "@2026.501.5", "go/" + goName + "@2026.501.5",
		"maven/" + mavenName + "@2026.501.5", "npm/" + npmName + "@2026.501.5", "npm/" + npmName + "@" + shaA,
	}
	if got := deadOf(plan); !same(got, wantDead) {
		t.Fatalf("dead: %v, want %v", got, wantDead)
	}
	for _, d := range described {
		if got := ruleFor(t, plan.Kept, d[0]+"/"+d[1]+"@2026.601.10"); got != sbomgc.KeptArtifactPresent {
			t.Errorf("the rule of %s/%s@2026.601.10: %q", d[0], d[1], got)
		}
		if got := ruleFor(t, plan.Kept, d[0]+"/"+d[1]+"@2026.801.30"); got != engine.KeptRelease {
			t.Errorf("the rule of %s/%s@2026.801.30: %q", d[0], d[1], got)
		}
	}
	if got := ruleFor(t, plan.Kept, "npm/"+npmName+"@"+shaB); got != pins.ByCI {
		t.Errorf("the rule of the digest-pinned document: %q", got)
	}

	// The sweep plans this type last. The daemon type deleted the daemon
	// version earlier in the same run, so its document loses its keep in
	// this run: PinnedBy reads what is stored when it is asked.
	if there, err := daemons.Delete(ctx, f.env.Deps, "daemons", daemonName, "2026.601.10"); err != nil || !there {
		t.Fatalf("daemons.Delete: %v %v", there, err)
	}
	plan = f.plan(p)
	wantDead = append([]string{"daemon/" + daemonName + "@2026.501.5", "daemon/" + daemonName + "@2026.601.10"}, wantDead[1:]...)
	if got := deadOf(plan); !same(got, wantDead) {
		t.Fatalf("dead after the daemon version went: %v, want %v", got, wantDead)
	}

	applied := f.delete(plan, engine.GraceAt(time.Now(), settings.DefaultGrace))
	if got := named(applied.Deleted); !same(got, wantDead) || len(applied.Errors) != 0 || len(applied.Withheld) != 0 || len(applied.Freed) != len(wantDead) {
		t.Errorf("applied: %+v", applied)
	}
	for _, b := range applied.Freed {
		if _, err := os.Stat(filepath.Join(f.env.Data, filepath.FromSlash(strings.TrimPrefix(b.Key, "file:")))); !os.IsNotExist(err) {
			t.Errorf("a freed file is still on the volume: %s (%v)", b.Key, err)
		}
	}
	for _, d := range described {
		f.wantGone(d[0], d[1], "2026.501.5")
		f.wantThere(d[0], d[1], "2026.701.20")
		f.wantThere(d[0], d[1], "2026.801.30")
		if d[0] == "daemon" {
			f.wantGone(d[0], d[1], "2026.601.10")
		} else {
			f.wantThere(d[0], d[1], "2026.601.10")
		}
	}
	f.wantGone("npm", npmName, shaA)
	f.wantThere("npm", npmName, shaB)
	// The artifacts are not this type's to delete.
	if versions, err := npm.Versions(ctx, f.env.Pool, "npm", npmName); err != nil || len(versions) != 1 {
		t.Errorf("the npm version: %v %v", versions, err)
	}
	if stored, err := maven.ListArtifactFiles(ctx, f.env.Pool, "maven", "eu.wohlben.qits", "qits-eventstream"); err != nil || len(stored) != 1 {
		t.Errorf("the Maven file: %v %v", stored, err)
	}
	// A kept document is still served; a deleted one is not.
	agent := f.env.Idp.Agent(t)
	if res, _ := f.env.Request(t, "GET", sbom.Mount+"/npm/"+npmName+"/-/2026.601.10", agent, ""); res.StatusCode != 200 {
		t.Errorf("a kept document: %d", res.StatusCode)
	}
	if res, _ := f.env.Request(t, "GET", sbom.Mount+"/npm/"+npmName+"/-/2026.501.5", agent, ""); res.StatusCode != 404 {
		t.Errorf("a deleted document: %d", res.StatusCode)
	}
	if again := f.plan(p); len(again.Dead) != 0 {
		t.Errorf("the second plan: %v", deadOf(again))
	}
}

// A store that cannot be read is an error, never "nothing is stored": the
// type then deletes nothing in this run.
func TestAnUnreadableStoreIsAnError(t *testing.T) {
	f := start(t)
	f.daemon(daemonName, "2026.601.10")
	f.four("daemon", daemonName)
	candidates := f.enumerate()
	f.exec(`ALTER TABLE daemons_binary RENAME TO daemons_binary_away`)
	if keeps, err := f.a.PinnedBy(context.Background(), candidates, pins.None()); err == nil || keeps != nil {
		t.Errorf("PinnedBy with an unreadable daemon store: %v", err)
	}
	// A run with no released document reads no store.
	f.exec(`DELETE FROM stored_file WHERE repository = 'sboms'`)
	f.document("daemon", daemonName, shaA, 10)
	if _, err := f.a.PinnedBy(context.Background(), f.enumerate(), pins.None()); err != nil {
		t.Errorf("PinnedBy with no released document: %v", err)
	}
}
