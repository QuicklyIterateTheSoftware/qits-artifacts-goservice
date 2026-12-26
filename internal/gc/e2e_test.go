package gc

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
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/contenthash"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/daemons"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/docs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/settings"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gomod"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/maven"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/npm"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/oci"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/sbom"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

// The end-to-end tests: the real families, the real adapters, the real
// routes. Every artifact is published over HTTP as a CI run publishes it.

const goLib = "qits." + testkit.Domain + "/lib"

// storeFamilies are the families that store artifacts.
func storeFamilies() []app.Family {
	return []app.Family{contenthash.Family(), maven.Family(), npm.Family(), gomod.Family(), oci.Family(), docs.Family(), sbom.Family(), daemons.Family(), blobs.Family()}
}

// realStore runs a service with every storing family and the real GC.
func realStore(t *testing.T, opts testkit.Options, change func(*settings.Settings)) *testkit.Env {
	t.Helper()
	env, _ := start(t, opts, change, nil, storeFamilies()...)
	return env
}

// publisher publishes through a service's routes.
type publisher struct {
	t   testing.TB
	url string
	ci  string
}

func publisherOf(t testing.TB, env *testkit.Env) publisher {
	return publisher{t: t, url: env.URL, ci: env.Idp.CIRun(t)}
}

// send returns the status; a transport error is status 0.
func (p publisher) send(method, path string, body []byte, contentType string) (int, string) {
	req, err := http.NewRequest(method, p.url+path, bytes.NewReader(body))
	if err != nil {
		return 0, err.Error()
	}
	req.Header.Set("Authorization", "Bearer "+p.ci)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer res.Body.Close()
	var out bytes.Buffer
	_, _ = out.ReadFrom(res.Body)
	return res.StatusCode, out.String()
}

func (p publisher) put(method, path string, body []byte, contentType string) error {
	if status, out := p.send(method, path, body, contentType); status != 201 {
		return fmt.Errorf("%s %s: %d %s", method, path, status, out)
	}
	return nil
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

func (p publisher) daemon(name, version string) error {
	return p.put("PUT", "/artifacts/daemons/"+name+"/"+version, []byte("binary of "+name+" "+version), "application/octet-stream")
}

func (p publisher) site(name, version string) error {
	return p.put("PUT", "/artifacts/docs/docs/"+name+"/-/"+version, tarGz("index.html", name+" "+version), "application/gzip")
}

func (p publisher) sbom(packageType, name, version string) error {
	document := `{"bomFormat":"CycloneDX","specVersion":"1.6","version":1,"metadata":{"component":{"name":"` + name + `","version":"` + version + `"}}}`
	return p.put("PUT", "/artifacts/sboms/"+packageType+"/"+name+"/-/"+version, []byte(document), "application/vnd.cyclonedx+json")
}

func mavenRel(artifact, version, ext string) string {
	return "eu/wohlben/qits/" + artifact + "/" + version + "/" + artifact + "-" + version + ext
}

func (p publisher) mavenVersion(artifact, version string) error {
	pom := "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<project>\n  <modelVersion>4.0.0</modelVersion>\n  <groupId>eu.wohlben.qits</groupId>\n  <artifactId>" +
		artifact + "</artifactId>\n  <version>" + version + "</version>\n</project>\n"
	if err := p.put("PUT", "/artifacts/maven/maven/"+mavenRel(artifact, version, ".pom"), []byte(pom), "application/xml"); err != nil {
		return err
	}
	return p.put("PUT", "/artifacts/maven/maven/"+mavenRel(artifact, version, ".jar"), []byte("jar of "+artifact+" "+version), "application/java-archive")
}

func (p publisher) npmVersion(name, version string) error {
	manifest := `{"name":"` + name + `","version":"` + version + `"`
	tarball := tarGz("package/package.json", manifest+"}\n")
	shasum := sha1.Sum(tarball)
	integrity := sha512.Sum512(tarball)
	document := `{"_id":"` + name + `","name":"` + name + `","dist-tags":{"latest":"` + version + `"},"versions":{"` + version + `":` +
		manifest + `,"_id":"` + name + `@` + version + `","dist":{"shasum":"` + hex.EncodeToString(shasum[:]) + `","integrity":"sha512-` +
		base64.StdEncoding.EncodeToString(integrity[:]) + `"}}},"access":"public","_attachments":{"` + name + `-` + version +
		`.tgz":{"content_type":"application/octet-stream","data":"` + base64.StdEncoding.EncodeToString(tarball) + `","length":` +
		fmt.Sprint(len(tarball)) + `}}}`
	return p.put("PUT", "/artifacts/npm/npm/"+name, []byte(document), "application/json")
}

func (p publisher) goVersion(module, version string) error {
	mod := "module " + module + "\n\ngo 1.24\n"
	var zipped bytes.Buffer
	z := zip.NewWriter(&zipped)
	for _, e := range [][2]string{{"go.mod", mod}, {"hello.go", "package hello\n\nconst V = \"" + version + "\"\n"}} {
		w, _ := z.Create(module + "@" + version + "/" + e[0])
		_, _ = w.Write([]byte(e[1]))
	}
	_ = z.Close()
	at := gomod.Mount + "/go/" + gomod.Escape(module) + "/@v/" + gomod.Escape(version)
	if err := p.put("PUT", at+".mod", []byte(mod), "text/plain; charset=utf-8"); err != nil {
		return err
	}
	return p.put("PUT", at+".zip", zipped.Bytes(), "application/zip")
}

// image pushes one build of qits/<image> under the tag. The build is named
// by the tag, so every tag has its own config, layer and manifest.
func (p publisher) image(image, tag string) (manifest, config, layer string, err error) {
	configBody := []byte(`{"architecture":"amd64","os":"linux","config":{},"rootfs":{"type":"layers","diff_ids":[]},"build":"` + image + ":" + tag + `"}`)
	layerBody := []byte("layer of " + image + ":" + tag)
	for _, blob := range [][]byte{configBody, layerBody} {
		if err = p.put("POST", "/v2/qits/"+image+"/blobs/uploads/?digest="+digestOf(blob), blob, "application/octet-stream"); err != nil {
			return
		}
	}
	const mediaType = "application/vnd.oci.image.manifest.v1+json"
	document := []byte(fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,`+
		`"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":%q,"size":%d},`+
		`"layers":[{"mediaType":"application/vnd.oci.image.layer.v1.tar+gzip","digest":%q,"size":%d}]}`,
		mediaType, digestOf(configBody), len(configBody), digestOf(layerBody), len(layerBody)))
	err = p.put("PUT", "/v2/qits/"+image+"/manifests/"+tag, document, mediaType)
	return digestOf(document), digestOf(configBody), digestOf(layerBody), err
}

// baseline uploads one CI baseline.
func (p publisher) baseline(content string) error {
	req, err := http.NewRequest("POST", p.url+"/artifacts/api/repositories/ci-baselines/blobs", strings.NewReader(`{"baseline":"`+content+`"}`))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+p.ci)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Artifacts-Meta-git.repository.name", "qits-contract-service")
	req.Header.Set("X-Artifacts-Meta-qits.path", "baselines/"+content+".json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != 201 {
		return fmt.Errorf("baseline upload: %d", res.StatusCode)
	}
	return nil
}

// ageEverything makes every row and every file of the store look `by`
// older. No route can set a publish time.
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

// volumeFiles lists the files of the volume under the given top
// directories, without the staging area.
func volumeFiles(t testing.TB, env *testkit.Env) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(env.Data, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(env.Data, path)
		rel = filepath.ToSlash(rel)
		if !strings.HasPrefix(rel, ".") && !strings.Contains(rel, "/_uploads/") {
			out = append(out, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(out)
	return out
}

func column(t testing.TB, env *testkit.Env, sql string, args ...any) []string {
	t.Helper()
	rows, err := env.Pool.Query(context.Background(), sql, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

// rowsAndFilesAgree proves the store is consistent: every stored_file row
// has its file, and every file of a plain family has its row.
func rowsAndFilesAgree(t testing.TB, env *testkit.Env) {
	t.Helper()
	rowed := map[string]bool{}
	for _, path := range column(t, env, `select path from stored_file`) {
		rowed[path] = true
		if _, err := os.Stat(filepath.Join(env.Data, filepath.FromSlash(path))); err != nil {
			t.Errorf("a row without its file: %s", path)
		}
	}
	for _, rel := range volumeFiles(t, env) {
		if !strings.HasPrefix(rel, "oci/") && !rowed[rel] {
			t.Errorf("a file without its row: %s", rel)
		}
	}
}

// pinsFor is a supplied pin set as qits-orchestrator sends it: a daemon is
// pinned as a dependency.
func pinsFor(deployments, dependencies string) string {
	return `{"pins":{"deployments":{"pins":[` + deployments + `]},` +
		`"dependencies":{"generatedAt":"2026-09-04T20:00:00Z","repositories":[],"pins":[` + dependencies + `]},` +
		`"workspaceLaunches":{"generatedAt":"2026-09-05T06:00:00Z","pins":[]},"projectLaunches":{"generatedAt":"2026-09-05T06:00:00Z","pins":[]},` +
		`"runnerImages":{"generatedAt":"2026-12-22T22:00:00Z","pins":[]}}}`
}

// e2ePins pin version 1 of everything: the oldest, which nothing else keeps.
var e2ePins = pinsFor(
	`{"applicationName":"app","shas":["2026.1.1"]}`,
	`{"ecosystem":"daemon","name":"ci-daemon","version":"2026.1.1"},`+
		`{"ecosystem":"maven","name":"eu.wohlben.qits:lib","version":"2026.1.1"},`+
		`{"ecosystem":"npm","name":"pkg","version":"2026.1.1"},`+
		`{"ecosystem":"go","name":"`+goLib+`","version":"v0.1.0"}`)

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// publishGeneration publishes version n of one identity group per family.
func (p publisher) generation(n int) error {
	v := fmt.Sprintf("2026.1.%d", n)
	steps := []func() error{
		func() error { return p.daemon("ci-daemon", v) },
		func() error { return p.site("site", v) },
		func() error { return p.mavenVersion("lib", v) },
		func() error { return p.npmVersion("pkg", v) },
		func() error { return p.goVersion(goLib, fmt.Sprintf("v0.%d.0", n)) },
		func() error { _, _, _, err := p.image("app", v); return err },
		func() error { return p.sbom("npm", "pkg", v) },
	}
	for _, step := range steps {
		if err := step(); err != nil {
			return err
		}
	}
	return nil
}

// What stands of each family after a run, read from the rows.
func standing(t testing.TB, env *testkit.Env) map[string][]string {
	return map[string][]string{
		"daemons": column(t, env, `select version from daemons_binary where name = 'ci-daemon' order by 1`),
		"docs":    column(t, env, `select version from docs_site where name = 'site' order by 1`),
		"maven":   column(t, env, `select distinct version from maven_file where artifact_id = 'lib' and version is not null order by 1`),
		"npm":     column(t, env, `select version from npm_version where package_name = 'pkg' order by 1`),
		"go":      column(t, env, `select distinct version from gomod_file where module_path = $1 order by 1`, goLib),
		"oci":     column(t, env, `select tag from oci_tag order by 1`),
		"sboms":   column(t, env, `select version from sbom_document where package_name = 'pkg' order by 1`),
	}
}

func wantStanding(t testing.TB, env *testkit.Env, want map[string]string) {
	t.Helper()
	got := standing(t, env)
	for family, versions := range want {
		if strings.Join(got[family], " ") != versions {
			t.Errorf("%s: stands %v, want %s", family, got[family], versions)
		}
	}
}

// THE END-TO-END RUN. Five versions of one thing per family: four old, one
// young. Version 1 is pinned. The belt keeps the two newest (4 and 5). So 2
// and 3 are dead in every family, and a sweep must take exactly those, rows
// and files together. (Docs have no pin, as in Java: there 1 goes too.)
func TestEndToEndEveryFamily(t *testing.T) {
	env := realStore(t, testkit.Options{}, nil)
	p := publisherOf(t, env)
	for n := 1; n <= 4; n++ {
		must(t, p.generation(n))
	}
	ageEverything(t, env, 30*24*time.Hour)
	must(t, p.generation(5))
	// A CI baseline: these pins do not name any, so all stay.
	must(t, p.baseline("a baseline"))

	all := "2026.1.1 2026.1.2 2026.1.3 2026.1.4 2026.1.5"
	wantStanding(t, env, map[string]string{"docs": all, "maven": all, "npm": all, "sboms": all, "daemons": all, "oci": all,
		"go": "v0.1.0 v0.2.0 v0.3.0 v0.4.0 v0.5.0"})
	// Publishing through every family leaves no orphan: one row per file.
	rowsAndFilesAgree(t, env)
	before := volumeFiles(t, env)

	// The plan: it names what would go and changes nothing.
	plan := decode[planReport](t, post(t, env, "/artifacts/api/gc/plan", env.Idp.Admin(t), e2ePins))
	if !plan.Executable || len(plan.PinFailures) != 0 {
		t.Fatalf("plan: %v", plan.PinFailures)
	}
	if o := plan.Untouchable.Orphans; o == nil || o.FilesWithoutRow != 0 || o.Unowned != 0 || len(o.RowsWithoutFile) != 0 || o.Error != nil {
		t.Errorf("orphans after publishing: %+v", o)
	}
	wantDead := map[string]string{
		"daemon-binaries": "ci-daemon@2026.1.2 ci-daemon@2026.1.3",
		"docs":            "site@2026.1.1 site@2026.1.2 site@2026.1.3", // no pin source names a docs site
		"go-modules":      goLib + "@v0.2.0 " + goLib + "@v0.3.0",
		"maven-packages":  "eu.wohlben.qits:lib:2026.1.2 eu.wohlben.qits:lib:2026.1.3",
		"npm-packages":    "pkg@2026.1.2 pkg@2026.1.3",
		"oci-images":      "app:2026.1.2 app:2026.1.3",
		"sboms":           "npm/pkg@2026.1.2 npm/pkg@2026.1.3",
		"ci-baselines":    "", "ci-screenshots": "", "ci-videos": "",
	}
	deadOf := func(list []engine.Identity) string {
		var out []string
		for _, id := range list {
			out = append(out, id.Identity)
		}
		sort.Strings(out)
		return strings.Join(out, " ")
	}
	for _, line := range plan.Types {
		if line.Error != nil {
			t.Errorf("%s: %s", line.Type, *line.Error)
		}
		want := wantDead[line.Type]
		if line.Type == "sboms" {
			// A document lives while its artifact does. In a plan the npm
			// versions still stand, so their documents are kept. In a sweep
			// npm goes first, and the documents follow in the same run.
			want = ""
		}
		if got := deadOf(line.Dead); got != want {
			t.Errorf("plan %s: dead %q, want %q (kept %v)", line.Type, got, want, line.Kept)
		}
	}
	if strings.Join(volumeFiles(t, env), "\n") != strings.Join(before, "\n") {
		t.Fatal("a plan changed the volume")
	}

	// The sweep.
	sweep := decode[sweepReport](t, post(t, env, "/artifacts/api/gc/sweep", env.Idp.System(t), e2ePins))
	if sweep.Aborted != nil {
		t.Fatalf("aborted: %s", *sweep.Aborted)
	}
	for _, line := range sweep.Types {
		if line.Error != nil {
			t.Errorf("%s: %s", line.Type, *line.Error)
		}
		if got := deadOf(line.Deleted); got != wantDead[line.Type] {
			t.Errorf("sweep %s: deleted %q, want %q", line.Type, got, wantDead[line.Type])
		}
		if len(line.WithheldByGraceWindow) != 0 {
			t.Errorf("%s: withheld %v", line.Type, line.WithheldByGraceWindow)
		}
	}
	// In rows.
	left := "2026.1.1 2026.1.4 2026.1.5"
	wantStanding(t, env, map[string]string{"docs": "2026.1.4 2026.1.5", "maven": left, "npm": left, "sboms": left, "daemons": left, "oci": left, "go": "v0.1.0 v0.4.0 v0.5.0"})
	// On disk: the files of the plain families are exactly those of versions 1, 4 and 5.
	rowsAndFilesAgree(t, env)
	after := volumeFiles(t, env)
	gone := map[string]bool{}
	for _, rel := range before {
		gone[rel] = true
	}
	for _, rel := range after {
		delete(gone, rel)
	}
	dead := func(rel string) bool {
		if strings.HasPrefix(rel, "docs/") && strings.Contains(rel, "2026.1.1") {
			return true
		}
		for _, mark := range []string{"2026.1.2", "2026.1.3", "v0.2.0", "v0.3.0"} {
			if strings.Contains(rel, mark) {
				return true
			}
		}
		return false
	}
	plain := 0
	for rel := range gone {
		if !strings.HasPrefix(rel, "oci/") {
			plain++
			if !dead(rel) {
				t.Errorf("a file of a kept version went: %s", rel)
			}
		}
	}
	for _, rel := range after {
		if !strings.HasPrefix(rel, "oci/") && dead(rel) {
			t.Errorf("a file of a deleted version stayed: %s", rel)
		}
	}
	if plain == 0 || sweep.Sweep.BlobsUnlinked < plain || sweep.Sweep.BytesReclaimed == 0 {
		t.Errorf("the receipt counts %d files for %d that went: %+v", sweep.Sweep.BlobsUnlinked, plain, sweep.Sweep)
	}
	// Over HTTP: a kept version answers, a deleted one does not.
	agent := env.Idp.Agent(t)
	for path, want := range map[string]int{
		"/artifacts/daemons/ci-daemon/2026.1.1":                         200,
		"/artifacts/daemons/ci-daemon/2026.1.2":                         404,
		"/artifacts/maven/maven/" + mavenRel("lib", "2026.1.4", ".jar"): 200,
		"/artifacts/maven/maven/" + mavenRel("lib", "2026.1.3", ".jar"): 404,
		"/artifacts/npm/npm/pkg/-/pkg-2026.1.1.tgz":                     200,
		"/artifacts/npm/npm/pkg/-/pkg-2026.1.2.tgz":                     404,
		gomod.Mount + "/go/" + gomod.Escape(goLib) + "/@v/v0.5.0.zip":   200,
		gomod.Mount + "/go/" + gomod.Escape(goLib) + "/@v/v0.3.0.zip":   404,
		"/v2/qits/app/manifests/2026.1.1":                               200,
		"/v2/qits/app/manifests/2026.1.2":                               404,
	} {
		if res, _ := env.Request(t, "GET", path, agent, ""); res.StatusCode != want {
			t.Errorf("GET %s: %d, want %d", path, res.StatusCode, want)
		}
	}
	// npm leaves a tombstone: the deleted version cannot come back with other bytes.
	if got := column(t, env, `select version from npm_version_tombstone where package_name = 'pkg' order by 1`); strings.Join(got, " ") != "2026.1.2 2026.1.3" {
		t.Errorf("npm tombstones: %v", got)
	}
	if got := column(t, env, `select path from stored_file where repository = 'ci-baselines'`); len(got) != 1 {
		t.Errorf("the baseline: %v", got)
	}

	// OCI takes two runs, as in Java: the tags went in run 1, so their
	// manifests are untagged now. Run 2 takes the manifests and the blobs
	// only they named.
	ageEverything(t, env, 30*24*time.Hour)
	manifestsBefore := len(column(t, env, `select digest from oci_manifest`))
	sweep = decode[sweepReport](t, post(t, env, "/artifacts/api/gc/sweep", env.Idp.System(t), e2ePins))
	if sweep.Aborted != nil {
		t.Fatalf("aborted: %s", *sweep.Aborted)
	}
	for _, line := range sweep.Types {
		if line.Error != nil {
			t.Errorf("run 2 %s: %s", line.Type, *line.Error)
		}
		if line.Type != "oci-images" && len(line.Deleted) != 0 {
			t.Errorf("run 2 %s deleted %v", line.Type, line.Deleted)
		}
	}
	if got := len(column(t, env, `select digest from oci_manifest`)); manifestsBefore != 5 || got != 3 {
		t.Errorf("manifests: %d before run 2, %d after; want 5 and 3", manifestsBefore, got)
	}
	final := volumeFiles(t, env)
	for _, tag := range []string{"2026.1.2", "2026.1.3"} {
		_, config, layer, _ := digestsOf("app", tag)
		for _, digest := range []string{config, layer} {
			if blobOnDisk(final, digest) {
				t.Errorf("the blob %s of the deleted tag %s is still on the volume", digest, tag)
			}
		}
	}
	for _, tag := range []string{"2026.1.1", "2026.1.4", "2026.1.5"} {
		manifest, config, layer, _ := digestsOf("app", tag)
		for _, digest := range []string{manifest, config, layer} {
			if !blobOnDisk(final, digest) {
				t.Errorf("the blob %s of the kept tag %s went", digest, tag)
			}
		}
	}
	wantStanding(t, env, map[string]string{"docs": "2026.1.4 2026.1.5", "maven": left, "npm": left, "sboms": left, "daemons": left, "oci": left, "go": "v0.1.0 v0.4.0 v0.5.0"})
	rowsAndFilesAgree(t, env)
}

// digestsOf are the digests publisher.image makes for a tag.
func digestsOf(image, tag string) (manifest, config, layer string, err error) {
	configBody := []byte(`{"architecture":"amd64","os":"linux","config":{},"rootfs":{"type":"layers","diff_ids":[]},"build":"` + image + ":" + tag + `"}`)
	layerBody := []byte("layer of " + image + ":" + tag)
	const mediaType = "application/vnd.oci.image.manifest.v1+json"
	document := []byte(fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,`+
		`"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":%q,"size":%d},`+
		`"layers":[{"mediaType":"application/vnd.oci.image.layer.v1.tar+gzip","digest":%q,"size":%d}]}`,
		mediaType, digestOf(configBody), len(configBody), digestOf(layerBody), len(layerBody)))
	return digestOf(document), digestOf(configBody), digestOf(layerBody), nil
}

func blobOnDisk(files []string, digest string) bool {
	hexed := strings.TrimPrefix(digest, "sha256:")
	for _, rel := range files {
		if strings.HasSuffix(rel, "/blobs/sha256/"+hexed[:2]+"/"+hexed+"/data") {
			return true
		}
	}
	return false
}
