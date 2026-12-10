package backfill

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
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/contenthash"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/daemons"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/docs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/explorer"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc"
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

const goLib = "qits." + testkit.Domain + "/lib"

// families are the families of both services of a test. The backfill is
// registered without its background loop: a test drives the worker.
func families() []app.Family {
	return []app.Family{
		repositories.Family(), gc.FamilyWith(settings.Defaults(testkit.Domain)),
		contenthash.Family(), maven.Family(), npm.Family(), gomod.Family(), oci.Family(), docs.Family(), sbom.Family(), daemons.Family(), blobs.Family(),
		explorer.Family(),
		{Name: "backfill", Register: Register},
	}
}

// java is a running service that stands in for the old Java service: this
// service has its wire and its list APIs. The proxy in front of it checks
// that the new service sends its own bearer, and then asks with a token the
// stand-in accepts.
type java struct {
	env *testkit.Env
	// own is the bearer the new service must send; set once it runs.
	own atomic.Pointer[string]
	// token is a qits:system bearer of the stand-in's idp.
	token string
	// refuse, when set, makes the stand-in answer 500 to a matching path.
	refuse atomic.Pointer[string]
	// onWire runs before each request of an image path.
	onWire atomic.Pointer[func()]
	// wrongBearer counts requests that came with another credential.
	wrongBearer atomic.Int32
	mu          sync.Mutex
	asked       []string
}

func newJava(t *testing.T) *java {
	env := testkit.Start(t, testkit.Options{Families: families()})
	return &java{env: env, token: env.Idp.System(t)}
}

func (j *java) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if own := j.own.Load(); own == nil || r.Header.Get("Authorization") != "Bearer "+*own {
		j.wrongBearer.Add(1)
		http.Error(w, "not the service's own bearer", http.StatusUnauthorized)
		return
	}
	j.mu.Lock()
	j.asked = append(j.asked, r.URL.Path)
	j.mu.Unlock()
	if strings.HasPrefix(r.URL.Path, "/v2/") {
		if f := j.onWire.Load(); f != nil {
			(*f)()
		}
	}
	if refuse := j.refuse.Load(); refuse != nil && strings.Contains(r.URL.Path, *refuse) {
		http.Error(w, "broken", http.StatusInternalServerError)
		return
	}
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+j.token)
	j.env.Handler.ServeHTTP(w, r)
}

// newStore starts the new service with java as its upstream.
func newStore(t *testing.T, j *java) (*testkit.Env, *worker) {
	opts := testkit.Options{Families: families()}
	if j != nil {
		opts.Java = j
	}
	env := testkit.Start(t, opts)
	if j != nil {
		own := env.Idp.Own(t)
		j.own.Store(&own)
	}
	return env, workerOf(env.Deps)
}

// --- publishing, as a CI run does it ---

type publisher struct {
	t   testing.TB
	url string
	ci  string
}

func publisherOf(t testing.TB, env *testkit.Env) publisher {
	return publisher{t: t, url: env.URL, ci: env.Idp.CIRun(t)}
}

func (p publisher) put(method, path string, body []byte, contentType string) {
	p.t.Helper()
	req, err := http.NewRequest(method, p.url+path, bytes.NewReader(body))
	if err != nil {
		p.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+p.ci)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	defer res.Body.Close()
	var out bytes.Buffer
	_, _ = out.ReadFrom(res.Body)
	if res.StatusCode != 201 {
		p.t.Fatalf("%s %s: %d %s", method, path, res.StatusCode, out.String())
	}
}

func tarGz(name, content string) []byte {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	_ = tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(content))})
	_, _ = tw.Write([]byte(content))
	_ = tw.Close()
	_ = zw.Close()
	return buf.Bytes()
}

func digestOf(raw []byte) string {
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func mavenRel(artifact, version, ext string) string {
	return "eu/wohlben/qits/" + artifact + "/" + version + "/" + artifact + "-" + version + ext
}

// generation publishes version n of one thing per family.
func (p publisher) generation(n int) {
	v := fmt.Sprintf("2026.1.%d", n)
	p.put("PUT", "/artifacts/daemons/ci-daemon/"+v, []byte("binary of ci-daemon "+v), "application/octet-stream")
	p.put("PUT", "/artifacts/docs/docs/site/-/"+v, tarGz("index.html", "site "+v), "application/gzip")
	// A changelog site: the GC never judges or deletes one, so the check
	// must not require it either.
	p.put("PUT", "/artifacts/docs/docs/@changelog%2Fsite/-/"+v, tarGz("CHANGELOG.md", "changes "+v), "application/gzip")

	pom := "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<project>\n  <modelVersion>4.0.0</modelVersion>\n  <groupId>eu.wohlben.qits</groupId>\n  <artifactId>lib</artifactId>\n  <version>" + v + "</version>\n</project>\n"
	p.put("PUT", "/artifacts/maven/maven/"+mavenRel("lib", v, ".pom"), []byte(pom), "application/xml")
	p.put("PUT", "/artifacts/maven/maven/"+mavenRel("lib", v, ".jar"), []byte("jar of lib "+v), "application/java-archive")

	manifest := `{"name":"pkg","version":"` + v + `"`
	tarball := tarGz("package/package.json", manifest+"}\n")
	shasum := sha1.Sum(tarball)
	integrity := sha512.Sum512(tarball)
	document := `{"_id":"pkg","name":"pkg","dist-tags":{"latest":"` + v + `"},"versions":{"` + v + `":` +
		manifest + `,"_id":"pkg@` + v + `","dist":{"shasum":"` + hex.EncodeToString(shasum[:]) + `","integrity":"sha512-` +
		base64.StdEncoding.EncodeToString(integrity[:]) + `"}}},"access":"public","_attachments":{"pkg-` + v +
		`.tgz":{"content_type":"application/octet-stream","data":"` + base64.StdEncoding.EncodeToString(tarball) + `","length":` +
		fmt.Sprint(len(tarball)) + `}}}`
	p.put("PUT", "/artifacts/npm/npm/pkg", []byte(document), "application/json")

	goVersion := fmt.Sprintf("v0.%d.0", n)
	mod := "module " + goLib + "\n\ngo 1.24\n"
	var zipped bytes.Buffer
	z := zip.NewWriter(&zipped)
	for _, e := range [][2]string{{"go.mod", mod}, {"hello.go", "package hello\n\nconst V = \"" + goVersion + "\"\n"}} {
		w, _ := z.Create(goLib + "@" + goVersion + "/" + e[0])
		_, _ = w.Write([]byte(e[1]))
	}
	_ = z.Close()
	at := gomod.Mount + "/go/" + gomod.Escape(goLib) + "/@v/" + gomod.Escape(goVersion)
	p.put("PUT", at+".mod", []byte(mod), "text/plain; charset=utf-8")
	p.put("PUT", at+".zip", zipped.Bytes(), "application/zip")

	configBody := []byte(`{"architecture":"amd64","os":"linux","config":{},"rootfs":{"type":"layers","diff_ids":[]},"build":"app:` + v + `"}`)
	layerBody := []byte("layer of app:" + v)
	for _, blob := range [][]byte{configBody, layerBody} {
		p.put("POST", "/v2/qits/app/blobs/uploads/?digest="+digestOf(blob), blob, "application/octet-stream")
	}
	const mediaType = "application/vnd.oci.image.manifest.v1+json"
	image := []byte(fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,`+
		`"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":%q,"size":%d},`+
		`"layers":[{"mediaType":"application/vnd.oci.image.layer.v1.tar+gzip","digest":%q,"size":%d}]}`,
		mediaType, digestOf(configBody), len(configBody), digestOf(layerBody), len(layerBody)))
	p.put("PUT", "/v2/qits/app/manifests/"+v, image, mediaType)

	sbomDoc := `{"bomFormat":"CycloneDX","specVersion":"1.6","version":1,"metadata":{"component":{"name":"pkg","version":"` + v + `"}}}`
	p.put("PUT", "/artifacts/sboms/npm/pkg/-/"+v, []byte(sbomDoc), "application/vnd.cyclonedx+json")
}

// baseline uploads one CI baseline.
func (p publisher) baseline(content string) {
	p.t.Helper()
	req, _ := http.NewRequest("POST", p.url+"/artifacts/api/repositories/ci-baselines/blobs", strings.NewReader(`{"baseline":"`+content+`"}`))
	req.Header.Set("Authorization", "Bearer "+p.ci)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Artifacts-Meta-git.repository.name", "qits-contract-service")
	req.Header.Set("X-Artifacts-Meta-qits.path", "baselines/"+content+".json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 201 {
		p.t.Fatalf("baseline upload: %d", res.StatusCode)
	}
}

// ageEverything makes every row and every file of the store look `by` older.
func ageEverything(t testing.TB, env *testkit.Env, by time.Duration) {
	t.Helper()
	ctx := context.Background()
	rows, err := env.Pool.Query(ctx, `select table_name, column_name from information_schema.columns
		where table_schema = current_schema() and data_type = 'timestamp with time zone'
		  and table_name in (select table_name from information_schema.tables where table_schema = current_schema() and table_type = 'BASE TABLE')`)
	if err != nil {
		t.Fatal(err)
	}
	var updates []string
	for rows.Next() {
		var table, column string
		if err := rows.Scan(&table, &column); err != nil {
			t.Fatal(err)
		}
		updates = append(updates, fmt.Sprintf(`update %q set %q = %q - make_interval(secs => %d)`, table, column, column, int(by.Seconds())))
	}
	rows.Close()
	for _, sql := range updates {
		if _, err := env.Pool.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	err = filepath.WalkDir(env.Data, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		return os.Chtimes(path, info.ModTime().Add(-by), info.ModTime().Add(-by))
	})
	if err != nil {
		t.Fatal(err)
	}
}

func column(t testing.TB, env *testkit.Env, sql string, args ...any) string {
	t.Helper()
	rows, err := env.Pool.Query(context.Background(), sql, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	return strings.Join(out, " ")
}

// standing is what each family holds, read from the rows.
func standing(t testing.TB, env *testkit.Env) map[string]string {
	return map[string]string{
		"daemons":   column(t, env, `select version from daemons_binary where name = 'ci-daemon' order by 1`),
		"docs":      column(t, env, `select version from docs_site where name = 'site' order by 1`),
		"maven":     column(t, env, `select distinct version from maven_file where artifact_id = 'lib' and version is not null order by 1`),
		"npm":       column(t, env, `select version from npm_version where package_name = 'pkg' order by 1`),
		"go":        column(t, env, `select distinct version from gomod_file where module_path = $1 order by 1`, goLib),
		"oci":       column(t, env, `select tag from oci_tag order by 1`),
		"sboms":     column(t, env, `select version from sbom_document where package_name = 'pkg' order by 1`),
		"baselines": column(t, env, `select blob_id from blobs_record where repository = 'ci-baselines' and blob_id in (select split_part(path, '/', 4) from stored_file where repository = 'ci-baselines')`),
	}
}

// thePins pin version 1 of the daemon, maven, npm and go, and the image
// tag 2026.1.1 through a deployment.
const thePins = `{"pins":{"deployments":{"pins":[{"applicationName":"app","shas":["2026.1.1"]}]},` +
	`"ciDaemon":{"daemonName":"ci-daemon","daemonVersion":"2026.1.1","previousDaemonVersion":"","source":"adopted"},` +
	`"dependencies":{"generatedAt":"2026-09-04T20:00:00Z","repositories":[],"pins":[` +
	`{"ecosystem":"maven","name":"eu.wohlben.qits:lib","version":"2026.1.1"},` +
	`{"ecosystem":"npm","name":"pkg","version":"2026.1.1"},` +
	`{"ecosystem":"go","name":"` + goLib + `","version":"v0.1.0"}]},` +
	`"workspaceLaunches":{"generatedAt":"2026-09-05T06:00:00Z","pins":[]},"projectLaunches":{"generatedAt":"2026-09-05T06:00:00Z","pins":[]}}}`

// oldStore fills the stand-in: five versions of one thing per family, the
// first four old, and one CI baseline. Nobody ever read anything.
func oldStore(t *testing.T) *java {
	j := newJava(t)
	p := publisherOf(t, j.env)
	for n := 1; n <= 4; n++ {
		p.generation(n)
	}
	ageEverything(t, j.env, 30*24*time.Hour)
	p.generation(5)
	p.baseline("a baseline")
	return j
}

func decode[T any](t *testing.T, body string) T {
	t.Helper()
	var v T
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, body)
	}
	return v
}

func call(t *testing.T, env *testkit.Env, method, path, body string, want int) string {
	t.Helper()
	res, got := env.Request(t, method, path, env.Idp.Admin(t), body)
	if res.StatusCode != want {
		t.Fatalf("%s %s: %d %s, want %d", method, path, res.StatusCode, got, want)
	}
	return got
}

func check(t *testing.T, env *testkit.Env) CheckReport {
	t.Helper()
	return decode[CheckReport](t, call(t, env, "POST", checkPath, thePins, 200))
}

func report(t *testing.T, env *testkit.Env) Report {
	t.Helper()
	return decode[Report](t, call(t, env, "GET", backfillPath, "", 200))
}

func missingOf(c CheckReport) map[string]bool {
	out := map[string]bool{}
	for _, m := range c.Missing {
		out[m.Type+" "+m.Identity] = true
	}
	return out
}

// The whole migration: the check fails while the new store is empty, the
// backfill copies exactly what the GC keeps (the pinned version 1 that
// nobody read, the newest two by rule, the SBOMs of what came, the CI
// baseline), and then the check passes.
func TestTheBackfillCopiesWhatTheGCKeeps(t *testing.T) {
	j := oldStore(t)
	env, w := newStore(t, j)

	before := check(t, env)
	if before.Passed || before.Upstream != "on" || len(before.PinFailures) != 0 {
		t.Fatalf("check before: passed %v, upstream %s, pins %v", before.Passed, before.Upstream, before.PinFailures)
	}
	gone := missingOf(before)
	for _, want := range []string{"daemon-binaries ci-daemon@2026.1.1", "npm-packages pkg@2026.1.4", "maven-packages eu.wohlben.qits:lib:2026.1.1",
		"oci-images app:2026.1.1", "go-modules " + goLib + "@v0.1.0", "docs site@2026.1.5", "ci-baselines"} {
		found := gone[want]
		for k := range gone {
			if want == "ci-baselines" && strings.HasPrefix(k, "ci-baselines ") {
				found = true
			}
		}
		if !found {
			t.Errorf("the check before the backfill does not list %s: %v", want, before.Missing)
		}
	}

	started := decode[Report](t, call(t, env, "POST", backfillPath, thePins, 202))
	if started.Run == nil || started.Run.State != "running" || !started.Run.PinsGiven {
		t.Fatalf("started: %+v", started.Run)
	}
	w.work(context.Background())

	got := report(t, env)
	if got.Run.State != "done" || got.Failed.Items != 0 || got.Pending.Items != 0 || got.Copied.Items == 0 || got.Copied.Bytes == 0 {
		t.Fatalf("after the run: %+v %+v", got.Run, got)
	}
	keep := "2026.1.1 2026.1.4 2026.1.5"
	want := map[string]string{"daemons": keep, "docs": "2026.1.4 2026.1.5", "maven": keep, "npm": keep,
		"go": "v0.1.0 v0.4.0 v0.5.0", "oci": keep, "sboms": keep}
	stands := standing(t, env)
	for family, versions := range want {
		if stands[family] != versions {
			t.Errorf("%s: %q here, want %q", family, stands[family], versions)
		}
	}
	if stands["baselines"] == "" {
		t.Error("the CI baseline was not copied")
	}
	if j.wrongBearer.Load() != 0 {
		t.Errorf("%d requests reached the old store without the service's own bearer", j.wrongBearer.Load())
	}

	after := check(t, env)
	if !after.Passed || len(after.Missing) != 0 || len(after.UnmatchedPins) != 0 || after.Required == 0 || after.Resolved != after.Required {
		t.Fatalf("check after: %+v", after)
	}

	// A second run copies nothing: everything is here.
	call(t, env, "POST", backfillPath, thePins, 202)
	w.work(context.Background())
	second := report(t, env)
	if second.Run.ID == got.Run.ID || second.Run.State != "done" || second.Copied.Items != 0 || second.Copied.Bytes != 0 || second.Present.Items == 0 {
		t.Errorf("the second run: %+v copied %+v present %+v", second.Run, second.Copied, second.Present)
	}
}

// One item the old store cannot give is reported with its reason, and the
// rest is copied. The check lists it. A POST after the old store is fixed
// continues the run, and then the check passes.
func TestAFailingItemDoesNotStopTheRun(t *testing.T) {
	j := oldStore(t)
	env, w := newStore(t, j)
	broken := "/artifacts/daemons/ci-daemon/2026.1.4"
	j.refuse.Store(&broken)

	call(t, env, "POST", backfillPath, thePins, 202)
	w.work(context.Background())
	got := report(t, env)
	if got.Run.State != "stopped" || got.Failed.Items != 1 || len(got.FailedItems) != 1 {
		t.Fatalf("after the run: %+v failed %+v", got.Run, got.FailedItems)
	}
	if f := got.FailedItems[0]; f.Identity != "ci-daemon@2026.1.4" || !strings.Contains(f.Error, "500") || f.Attempts < 1 {
		t.Errorf("the failed item: %+v", f)
	}
	if !strings.Contains(got.Run.Note, "1 items failed") {
		t.Errorf("the note: %q", got.Run.Note)
	}
	if s := standing(t, env); s["daemons"] != "2026.1.1 2026.1.5" || s["npm"] != "2026.1.1 2026.1.4 2026.1.5" {
		t.Errorf("the rest was not copied: %v", s)
	}
	c := check(t, env)
	if c.Passed || len(c.Missing) != 1 || c.Missing[0].Identity != "ci-daemon@2026.1.4" || c.Missing[0].Reason != "only in the old store" {
		t.Fatalf("the check: %+v", c.Missing)
	}

	j.refuse.Store(nil)
	resumed := decode[Report](t, call(t, env, "POST", backfillPath, "", 202))
	if resumed.Run.ID != got.Run.ID || resumed.Run.State != "running" {
		t.Fatalf("POST did not continue the stopped run: %+v", resumed.Run)
	}
	w.work(context.Background())
	if r := report(t, env); r.Run.State != "done" || r.Failed.Items != 0 {
		t.Fatalf("after the second start: %+v", r.Run)
	}
	if c := check(t, env); !c.Passed {
		t.Fatalf("the check after the fix: %+v", c.Missing)
	}
}

// A process that stops in the middle (SIGTERM, a deploy) leaves the run
// running; the next one continues it from its rows.
func TestARunContinuesAfterARestart(t *testing.T) {
	j := oldStore(t)
	env, w := newStore(t, j)
	call(t, env, "POST", backfillPath, thePins, 202)

	// The process stops at its first image copy: the keep closures have
	// copied a part already, the rest waits in rows.
	ctx, stop := context.WithCancel(context.Background())
	cancel := func() { stop() }
	j.onWire.Store(&cancel)
	w.work(ctx)
	j.onWire.Store(nil)

	mid := report(t, env)
	if mid.Run.State != "running" {
		t.Fatalf("a stopped process ended the run: %+v", mid.Run)
	}
	if mid.Copied.Items == 0 || mid.Pending.Items == 0 {
		t.Fatalf("the first process left no rows: %+v", mid)
	}

	// The next process: a new worker on the same database and volume.
	next := &worker{d: env.Deps, kick: make(chan struct{}, 1), now: env.Deps.Clock}
	next.work(context.Background())
	done := report(t, env)
	if done.Run.ID != mid.Run.ID || done.Run.State != "done" || done.Failed.Items != 0 {
		t.Fatalf("after the restart: %+v", done.Run)
	}
	if c := check(t, env); !c.Passed {
		t.Fatalf("the check: %+v", c.Missing)
	}
}

// With the upstream off the backfill refuses, and the check still reads
// this store: a missing file fails it, a pin that names nothing does not.
func TestTheCheckWithTheUpstreamOff(t *testing.T) {
	env, _ := newStore(t, nil)
	res, body := env.Request(t, "POST", backfillPath, env.Idp.System(t), thePins)
	if res.StatusCode != http.StatusConflict || !strings.Contains(body, "QITS_ARTIFACTS_JAVA_ORIGIN=off") {
		t.Fatalf("POST backfill with the upstream off: %d %s", res.StatusCode, body)
	}
	p := publisherOf(t, env)
	p.generation(1)

	c := check(t, env)
	if !c.Passed || c.Upstream != "off" || c.Required == 0 {
		t.Fatalf("the check: %+v", c)
	}
	// Version 1 of everything is here, so only the deployment pin of a tag
	// that never existed names nothing.
	pinned := strings.Replace(thePins, `"shas":["2026.1.1"]`, `"shas":["2026.1.1","9.9.9"]`, 1)
	c = decode[CheckReport](t, call(t, env, "POST", checkPath, pinned, 200))
	if !c.Passed || strings.Join(c.UnmatchedPins, ",") != "deployment image app:9.9.9" {
		t.Errorf("an unmatched pin: passed %v, %v", c.Passed, c.UnmatchedPins)
	}

	// A file of a kept version goes missing on the volume: the check reads
	// the volume and says so.
	jar := filepath.Join(env.Data, "maven", "maven", filepath.FromSlash(mavenRel("lib", "2026.1.1", ".jar")))
	if err := os.Remove(jar); err != nil {
		t.Fatal(err)
	}
	c = check(t, env)
	if c.Passed || len(c.Missing) != 1 || !strings.Contains(c.Missing[0].Reason, "is not on the volume") {
		t.Fatalf("a missing file: %+v", c.Missing)
	}
	// So does a file with other bytes of the same size.
	if err := os.WriteFile(jar, []byte(strings.Repeat("x", len("jar of lib 2026.1.1"))), 0o644); err != nil {
		t.Fatal(err)
	}
	c = check(t, env)
	if c.Passed || len(c.Missing) != 1 || !strings.Contains(c.Missing[0].Reason, "digest") {
		t.Fatalf("a changed file: %+v", c.Missing)
	}
	// Without pins in the body and with no pin source in reach, nothing passes.
	res, body = env.Request(t, "GET", checkPath, env.Idp.Admin(t), "")
	if res.StatusCode != 200 || decode[CheckReport](t, body).Passed {
		t.Errorf("a check without pins: %d %s", res.StatusCode, body)
	}
	if r := report(t, env); r.Run != nil || r.Upstream != "off" {
		t.Errorf("the report with no run: %+v", r)
	}
}

// Only an administrator and the platform may call the migration APIs.
func TestWhoMayCall(t *testing.T) {
	env, _ := newStore(t, nil)
	for _, bearer := range []string{env.Idp.Agent(t), env.Idp.CIRun(t), env.Idp.Mint(t, []string{"qits:git:external"}, nil)} {
		for _, c := range [][2]string{{"GET", backfillPath}, {"POST", backfillPath}, {"GET", checkPath}, {"POST", checkPath}} {
			if res, _ := env.Request(t, c[0], c[1], bearer, ""); res.StatusCode != http.StatusForbidden {
				t.Errorf("%s %s: %d, want 403", c[0], c[1], res.StatusCode)
			}
		}
	}
	if res, _ := env.Request(t, "GET", backfillPath, "", ""); res.StatusCode != http.StatusUnauthorized {
		t.Errorf("without a token: %d", res.StatusCode)
	}
	if res, _ := env.Request(t, "GET", backfillPath, env.Idp.System(t), ""); res.StatusCode != 200 {
		t.Errorf("the platform: %d", res.StatusCode)
	}
}
