package purge

import (
	"archive/tar"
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
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/contenthash"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/docs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/settings"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/maven"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/npm"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/oci"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/releaseorigin"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/sbom"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// The seeded repositories.
const (
	repoDocs, repoMaven, repoNpm, repoImages, repoSboms = "docs", "maven", "npm", "qits", "sboms"
	group                                               = "eu.wohlben.qits"
	hashValue                                           = "v1:sha256:ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
)

// world is a running service with the five families and the purge.
type world struct {
	t   testing.TB
	env *testkit.Env
	// labels names the OCI digests of the test (sha256:<hex> -> "manifest x").
	labels map[string]string
}

// noGrace is the GC settings with no grace period: a purge takes an image
// that was pushed a moment ago. Its maintenance source answers one pin that
// names nothing of the seed (see unrelatedPins).
func noGrace() settings.Settings {
	s := withDefaultPins(settings.Defaults(testkit.Domain))
	s.Grace = 0
	return s
}

// maintenancePin is one row of GET /maintenance/api/pins.
type maintenancePin struct {
	Ecosystem  string  `json:"ecosystem"`
	Name       string  `json:"name"`
	Version    string  `json:"version"`
	Repository string  `json:"repository"`
	Manifest   string  `json:"manifestPath"`
	Via        *string `json:"via"`
}

// maintenance stands in for qits-maintenance: GET <base>/pins answers the
// pins as the service does, or status when it is not 200. It returns the
// base URL of the source.
func maintenance(t testing.TB, status int, pins ...maintenancePin) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/maintenance/api/pins" {
			http.NotFound(w, r)
			return
		}
		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"generatedAt": "2100-01-01T00:00:00Z", "repositories": []any{}, "pins": pins,
		})
	}))
	t.Cleanup(server.Close)
	return server.URL + "/maintenance/api"
}

// unrelatedPins is the shared maintenance source of noGrace: one pin of a
// package the seed never publishes, because a live platform never answers
// an empty set and the reader refuses one.
var unrelatedPins = sync.OnceValue(func() string {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"pins":[{"ecosystem":"maven","name":"com.example:unrelated","version":"1","repository":"elsewhere","manifestPath":"pom.xml","via":null}]}`))
	}))
	return server.URL + "/maintenance/api"
})

// withDefaultPins points the maintenance source at unrelatedPins.
func withDefaultPins(s settings.Settings) settings.Settings {
	s.Maintenance.BaseURL = unrelatedPins()
	return s
}

// start runs the service with the purge family f.
func start(t testing.TB, f app.Family) *world {
	t.Helper()
	env := testkit.Start(t, testkit.Options{Families: []app.Family{
		repositories.Family(), contenthash.Family(), docs.Family(), maven.Family(), npm.Family(), oci.Family(), sbom.Family(), f,
	}})
	return &world{t: t, env: env, labels: map[string]string{}}
}

func (w *world) ctx() context.Context { return context.Background() }

// send makes one request with extra headers and returns the status and the body.
func (w *world) send(method, path, bearer string, body []byte, headers map[string]string) (*http.Response, string) {
	w.t.Helper()
	req, err := http.NewRequest(method, w.env.URL+path, bytes.NewReader(body))
	if body == nil {
		req, err = http.NewRequest(method, w.env.URL+path, nil)
	}
	if err != nil {
		w.t.Fatal(err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return w.env.Do(w.t, req)
}

// publish sends one request as a CI run and wants a 201.
func (w *world) publish(method, path string, body []byte, headers map[string]string) {
	w.t.Helper()
	res, out := w.send(method, path, w.env.Idp.CIRun(w.t), body, headers)
	if res.StatusCode != 201 {
		w.t.Fatalf("%s %s: %d %s", method, path, res.StatusCode, out)
	}
}

func tarGz(t testing.TB, name, content string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(content))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// The project the application of the seed belongs to.
const project = "qits"

// site publishes one docs version with one file, index.html. from, when
// set, is its git.repository.name metadata, with the project of the seed.
func (w *world) site(name, version, from string) {
	w.t.Helper()
	if from == "" {
		w.siteOf(name, version, "", "")
		return
	}
	w.siteOf(name, version, from, project)
}

// siteOf is site with the project; "" sends no qits.project.slug metadata.
func (w *world) siteOf(name, version, from, project string) {
	w.t.Helper()
	headers := map[string]string{"Content-Type": "application/gzip"}
	if from != "" {
		headers["X-Artifacts-Meta-"+docs.MetaRepository] = from
	}
	if project != "" {
		headers["X-Artifacts-Meta-"+docs.MetaProject] = project
	}
	w.publish("PUT", "/artifacts/docs/"+repoDocs+"/"+name+"/-/"+version, tarGz(w.t, "index.html", name+" "+version), headers)
}

// mavenFile publishes <group path>/<artifact>/<version>/<artifact>-<version><ext>.
// hashed sends a content hash with a pom.
func (w *world) mavenFile(groupID, artifactID, version, ext string, hashed bool) {
	w.t.Helper()
	body := "jar of " + artifactID + " " + version + "\n"
	headers := map[string]string{"Content-Type": "application/java-archive"}
	if ext == ".pom" {
		body = "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<project>\n  <modelVersion>4.0.0</modelVersion>\n  <groupId>" + groupID +
			"</groupId>\n  <artifactId>" + artifactID + "</artifactId>\n  <version>" + version + "</version>\n</project>\n"
		headers["Content-Type"] = "application/xml"
		if hashed {
			headers[contenthash.Header] = hashValue
		}
	}
	w.publish("PUT", "/artifacts/maven/"+repoMaven+"/"+mavenPath(groupID, artifactID, version, ext), []byte(body), headers)
}

func mavenPath(groupID, artifactID, version, ext string) string {
	return strings.ReplaceAll(groupID, ".", "/") + "/" + artifactID + "/" + version + "/" + artifactID + "-" + version + ext
}

// mavenArtifactLevelFile stores a file outside every version directory. No
// route writes one (maven-metadata.xml is derived on read); only a copy
// from the retired Java service made such a row. So the test writes the
// file and its two rows as that copy did.
func (w *world) mavenArtifactLevelFile(rel string) {
	w.t.Helper()
	d := w.env.Deps
	path, err := maven.VolumePath(repoMaven, rel)
	if err != nil {
		w.t.Fatal(err)
	}
	temp, err := d.Volume.Stage(w.ctx(), strings.NewReader("artifact-level "+rel), blobfs.WriteOptions{})
	if err != nil {
		w.t.Fatal(err)
	}
	_, _, err = d.Files.Publish(w.ctx(), temp, files.New{Path: path, Repository: repoMaven, Source: files.SourceUpstream}, func(q *store.Queries) error {
		return q.MavenUpsertFile(w.ctx(), store.MavenUpsertFileParams{Path: path, Repository: repoMaven, RelPath: rel, File: rel[strings.LastIndex(rel, "/")+1:]})
	})
	if err != nil {
		w.t.Fatal(err)
	}
}

// hashOnly records a content hash of a version that has no file.
func (w *world) hashOnly(ecosystem, name, version string) {
	w.t.Helper()
	err := contenthash.Record(w.ctx(), w.env.Deps, contenthash.Entry{Ecosystem: ecosystem, Name: name, Version: version, Value: hashValue})
	if err != nil {
		w.t.Fatal(err)
	}
}

// npmVersion publishes one version as `npm publish` does, with one
// dist-tag on it and a content hash.
func (w *world) npmVersion(name, version, tag string) {
	w.t.Helper()
	manifest := `{"name":"` + name + `","version":"` + version + `"`
	tarball := tarGz(w.t, "package/package.json", manifest+"}\n")
	shasum := sha1.Sum(tarball)
	integrity := sha512.Sum512(tarball)
	document := `{"_id":"` + name + `","name":"` + name + `","dist-tags":{"` + tag + `":"` + version + `"},"versions":{"` + version + `":` +
		manifest + `,"_id":"` + name + `@` + version + `","dist":{"shasum":"` + hex.EncodeToString(shasum[:]) + `","integrity":"sha512-` +
		base64.StdEncoding.EncodeToString(integrity[:]) + `"}}},"access":"public","_attachments":{"` + name + `-` + version +
		`.tgz":{"content_type":"application/octet-stream","data":"` + base64.StdEncoding.EncodeToString(tarball) + `","length":` +
		fmt.Sprint(len(tarball)) + `}}}`
	w.publish("PUT", "/artifacts/npm/"+repoNpm+"/"+name, []byte(document), map[string]string{"Content-Type": "application/json", contenthash.Header: hashValue})
}

func digestOf(raw []byte) string {
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// manifest uploads the config and the layer of the build called label, and
// returns the manifest document. The same label gives the same manifest.
func (w *world) manifest(image, label string) []byte {
	w.t.Helper()
	config := []byte(`{"architecture":"amd64","os":"linux","config":{},"rootfs":{"type":"layers","diff_ids":[]},"build":"` + label + `"}`)
	layer := []byte("layer of " + label)
	for what, blob := range map[string][]byte{"config ": config, "layer ": layer} {
		w.labels[digestOf(blob)] = what + label
		w.publish("POST", "/v2/"+repoImages+"/"+image+"/blobs/uploads/?digest="+digestOf(blob), blob, map[string]string{"Content-Type": "application/octet-stream"})
	}
	document := []byte(fmt.Sprintf(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json",`+
		`"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":%q,"size":%d},`+
		`"layers":[{"mediaType":"application/vnd.oci.image.layer.v1.tar+gzip","digest":%q,"size":%d}]}`,
		digestOf(config), len(config), digestOf(layer), len(layer)))
	w.labels[digestOf(document)] = "manifest " + label
	return document
}

// image pushes the build called label under a tag, or by its digest when
// tag is "". It returns the manifest's digest.
func (w *world) image(image, tag, label string) string {
	w.t.Helper()
	document := w.manifest(image, label)
	ref := tag
	if ref == "" {
		ref = digestOf(document)
	}
	w.publish("PUT", "/v2/"+repoImages+"/"+image+"/manifests/"+ref, document, map[string]string{"Content-Type": "application/vnd.oci.image.manifest.v1+json"})
	return digestOf(document)
}

// sbom publishes a CycloneDX document for the coordinate.
func (w *world) sbom(packageType, name, version string) {
	w.t.Helper()
	document := `{"bomFormat":"CycloneDX","specVersion":"1.6","version":1,"metadata":{"component":{"name":"` + name + `","version":"` + version + `"}}}`
	w.publish("PUT", "/artifacts/sboms/"+packageType+"/"+name+"/-/"+version, []byte(document), map[string]string{"Content-Type": "application/vnd.cyclonedx+json"})
}

// origin records who released a version, as the event listener does.
// repository "" records a row that names a release request and no repository.
// The project is the one of the seed.
func (w *world) origin(packageType, name, version, repository string) {
	w.t.Helper()
	w.originOf(packageType, name, version, repository, project)
}

// originOf is origin with the project; "" records none.
func (w *world) originOf(packageType, name, version, repository, project string) {
	w.t.Helper()
	o := releaseorigin.Origin{PackageType: packageType, PackageName: name, Version: version}
	if repository == "" {
		request := "x-service-rr-1"
		o.ReleaseRequestQualifiedID = &request
	} else {
		o.RepositoryName = &repository
	}
	if project != "" {
		o.ProjectSlug = &project
	}
	if err := releaseorigin.Record(w.ctx(), w.env.Deps, o); err != nil {
		w.t.Fatal(err)
	}
}

// --- what stands: rows and files ---

// state is every row and every file of the five families, one line each.
// A test compares the state before and after a purge.
func (w *world) state() map[string]bool {
	w.t.Helper()
	t, d, ctx := w.t, w.env.Deps, w.ctx()
	out := map[string]bool{}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	versions, err := docs.Versions(ctx, d.DB, repoDocs)
	must(err)
	for _, v := range versions {
		out["row docs "+v.Name+"@"+v.Version] = true
	}
	mavenFiles, err := maven.ListFiles(ctx, d.DB, repoMaven)
	must(err)
	for _, f := range mavenFiles {
		out["row maven "+f.Path] = true
	}
	for _, ecosystem := range []string{contenthash.Maven, contenthash.NPM} {
		hashes, err := contenthash.ListRepository(ctx, d.DB, contenthash.RepositoryOf(ecosystem), ecosystem)
		must(err)
		for _, h := range hashes {
			out["row "+ecosystem+"-hash "+h.Name+"@"+h.Version] = true
		}
	}
	npmVersions, err := npm.RepositoryVersions(ctx, d.DB, repoNpm)
	must(err)
	for _, v := range npmVersions {
		out["row npm "+v.Package+"@"+v.Version] = true
	}
	tags, err := npm.RepositoryDistTags(ctx, d.DB, repoNpm)
	must(err)
	for _, tag := range tags {
		out["row npm-tag "+tag.Package+" "+tag.Tag+"="+tag.Version] = true
	}
	registry, err := oci.For(d)
	must(err)
	images, err := registry.Images(ctx, repoImages)
	must(err)
	for _, image := range images {
		ociTags, err := registry.Tags(ctx, repoImages, image.Name)
		must(err)
		for _, tag := range ociTags {
			out["row oci-tag "+image.Name+":"+tag.Tag+" -> "+w.label(tag.Digest)] = true
		}
		manifests, err := registry.Manifests(ctx, repoImages, image.Name)
		must(err)
		for _, m := range manifests {
			out["row oci-manifest "+image.Name+"@"+w.label(m.Digest)] = true
		}
	}
	sboms, err := sbom.List(ctx, d.DB, repoSboms)
	must(err)
	for _, e := range sboms {
		out["row sbom "+e.PackageType+"/"+e.PackageName+"@"+e.Version] = true
	}
	// The three tables below have no family read that lists them whole.
	for line, query := range map[string]string{
		"row stored ":        "select path from stored_file",
		"row npm-tombstone ": "select package_name || '@' || version from npm_version_tombstone",
		"row origin ":        "select package_type || ' ' || package_name || ' ' || version from release_origin",
	} {
		rows, err := w.env.Pool.Query(ctx, query)
		must(err)
		for rows.Next() {
			var text string
			must(rows.Scan(&text))
			out[line+text] = true
		}
		must(rows.Err())
	}
	// The volume. The OCI store has its own layout: its tags, its manifest
	// links and its blobs are named by what they are.
	const ociRepositories, ociBlobs = "oci/docker/registry/v2/repositories/" + repoImages + "/", "oci/docker/registry/v2/blobs/sha256/"
	must(filepath.WalkDir(w.env.Data, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		rel := filepath.ToSlash(strings.TrimPrefix(path, w.env.Data+"/"))
		parts := strings.Split(rel, "/")
		switch {
		case strings.HasPrefix(rel, ".tmp/"):
		case strings.HasPrefix(rel, ociRepositories) && strings.Contains(rel, "/_manifests/tags/") && strings.HasSuffix(rel, "/current/link"):
			image := strings.TrimPrefix(rel[:strings.Index(rel, "/_manifests/")], ociRepositories)
			out["file oci-tag "+image+":"+parts[len(parts)-3]] = true
		case strings.HasPrefix(rel, ociRepositories) && strings.Contains(rel, "/_manifests/revisions/sha256/"):
			image := strings.TrimPrefix(rel[:strings.Index(rel, "/_manifests/")], ociRepositories)
			out["file oci-manifest "+image+"@"+w.label("sha256:"+parts[len(parts)-2])] = true
		case strings.HasPrefix(rel, ociBlobs) && strings.HasSuffix(rel, "/data"):
			out["file oci-blob "+w.label("sha256:"+parts[len(parts)-2])] = true
		case strings.HasPrefix(rel, "oci/"):
		default:
			out["file "+rel] = true
		}
		return nil
	}))
	return out
}

func (w *world) label(digest string) string {
	if label, ok := w.labels[digest]; ok {
		return label
	}
	return digest
}

// minus returns the lines of a that are not in b, sorted.
func minus(a, b map[string]bool) []string {
	out := []string{}
	for line := range a {
		if !b[line] {
			out = append(out, line)
		}
	}
	sort.Strings(out)
	return out
}

// stored returns the row line and the file line of files on the volume.
func stored(t testing.TB, paths ...string) []string {
	var out []string
	for _, path := range paths {
		out = append(out, "row stored "+path, "file "+path)
	}
	return out
}

// docsLines: the lines of one docs version of the test (one file).
func docsLines(t testing.TB, site, version string) []string {
	t.Helper()
	dir, err := docs.Dir(repoDocs, site, version)
	if err != nil {
		t.Fatal(err)
	}
	return append(stored(t, dir+"/index.html"), "row docs "+site+"@"+version)
}

// mavenLines: the lines of one stored Maven file.
func mavenLines(t testing.TB, rel string) []string {
	t.Helper()
	path, err := maven.VolumePath(repoMaven, rel)
	if err != nil {
		t.Fatal(err)
	}
	return append(stored(t, path), "row maven "+rel)
}

// npmLines: the lines of one npm version. The tarball's path is read from
// the row, so call it before the purge.
func (w *world) npmLines(name, version string) []string {
	w.t.Helper()
	versions, err := npm.Versions(w.ctx(), w.env.Deps.DB, repoNpm, name)
	if err != nil {
		w.t.Fatal(err)
	}
	for _, v := range versions {
		if v.Version == version {
			return append(stored(w.t, v.TarballPath), "row npm "+name+"@"+version)
		}
	}
	w.t.Fatalf("no npm version %s@%s", name, version)
	return nil
}

// sbomLines: the lines of one SBOM document.
func sbomLines(t testing.TB, packageType, name, version string) []string {
	t.Helper()
	path, err := sbom.Path(packageType, name, version)
	if err != nil {
		t.Fatal(err)
	}
	return append(stored(t, path), "row sbom "+packageType+"/"+name+"@"+version)
}

// ociBuild: the lines of one build's manifest of an image: the row, the
// link, and the three blobs.
func ociBuild(image, label string) []string {
	return []string{
		"row oci-manifest " + image + "@manifest " + label, "file oci-manifest " + image + "@manifest " + label,
		"file oci-blob manifest " + label, "file oci-blob config " + label, "file oci-blob layer " + label,
	}
}

// ociTag: the lines of one tag.
func ociTag(image, tag, label string) []string {
	return []string{"row oci-tag " + image + ":" + tag + " -> manifest " + label, "file oci-tag " + image + ":" + tag}
}

func lines(groups ...[]string) []string {
	out := []string{}
	for _, g := range groups {
		out = append(out, g...)
	}
	sort.Strings(out)
	return out
}

// --- the purge call ---

// purge calls the API as the platform and returns the status and the body.
func (w *world) purge(application, body string) (*http.Response, string) {
	w.t.Helper()
	var raw []byte
	headers := map[string]string{}
	if body != "" {
		raw = []byte(body)
		headers["Content-Type"] = "application/json"
	}
	return w.send("POST", "/artifacts/api/applications/"+application+"/purge", w.env.Idp.System(w.t), raw, headers)
}

// removed calls the purge, wants a 200, and returns one line per package:
// "type repository name [versions]".
func (w *world) removed(application, body string) []string {
	w.t.Helper()
	res, out := w.purge(application, body)
	if res.StatusCode != 200 {
		w.t.Fatalf("purge %s %s: %d %s", application, body, res.StatusCode, out)
	}
	if got := res.Header.Get("Content-Type"); got != "application/json" {
		w.t.Errorf("Content-Type = %q", got)
	}
	var report struct {
		Application *string
		Removed     []struct {
			Type, Repository, Name string
			Versions               []string
		}
	}
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		w.t.Fatalf("%v: %s", err, out)
	}
	if report.Application == nil || *report.Application != application || report.Removed == nil {
		w.t.Fatalf("the report must echo the application and carry an array: %s", out)
	}
	got := []string{}
	for _, p := range report.Removed {
		if p.Versions == nil {
			w.t.Fatalf("versions must be an array: %s", out)
		}
		if !sort.StringsAreSorted(p.Versions) {
			w.t.Errorf("versions must be sorted: %s", out)
		}
		for i, v := range p.Versions {
			p.Versions[i] = w.label(v)
		}
		got = append(got, p.Type+" "+p.Repository+" "+p.Name+" ["+strings.Join(p.Versions, ", ")+"]")
	}
	return got
}

func equal(t testing.TB, what string, got, want []string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("%s:\n got:\n  %s\nwant:\n  %s", what, strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}
