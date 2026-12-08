package maven_test

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/config"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/maven"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
)

// A release deploys and resolves: the exact bytes, the Java service's
// headers, and HEAD as GET without a body.
func TestAReleaseDeploysAndResolves(t *testing.T) {
	s := start(t, nil, nil)
	base := "eu/wohlben/qits/round-trip/1.0.0/round-trip-1.0.0"
	jar, thePom := "round trip jar bytes", pom("eu.wohlben.qits", "round-trip", "1.0.0")

	res, body := s.put(base+".jar", jar, "Content-Type: application/java-archive")
	expect(t, "PUT jar", res, body, 201, "stored\n")
	if res.Header.Get("Location") != "" {
		t.Error("a deploy answers no Location")
	}
	res, body = s.put(base+".pom", thePom)
	expect(t, "PUT pom", res, body, 201, "stored\n")

	for _, method := range []string{"GET", "HEAD"} {
		res, body = s.send(method, base+".jar", s.agent, nil, "Range: bytes=0-3", `If-None-Match: "`+digest("sha256", jar)+`"`)
		want := jar
		if method == "HEAD" {
			want = ""
		}
		if res.StatusCode != 200 || body != want { // Range and If-None-Match are ignored
			t.Fatalf("%s: %d %q", method, res.StatusCode, body)
		}
		for name, want := range map[string]string{
			"Content-Type":    "application/octet-stream",
			"Content-Length":  "20",
			"Etag":            `"` + digest("sha256", jar) + `"`,
			"Cache-Control":   "public, max-age=31536000, immutable",
			"Last-Modified":   "",
			"Accept-Ranges":   "",
			"X-Qits-Upstream": "",
		} {
			if got := res.Header.Get(name); got != want {
				t.Errorf("%s %s: %q, want %q", method, name, got, want)
			}
		}
	}
	// A pom is application/octet-stream too.
	if res, body = s.get(base + ".pom"); body != thePom || res.Header.Get("Content-Type") != "application/octet-stream" {
		t.Errorf("pom: %q %q", body, res.Header.Get("Content-Type"))
	}

	// The file is on the volume in the layout a Maven client knows, and
	// the database holds only its metadata.
	if got, ok := s.onVolume(base + ".jar"); !ok || got != jar {
		t.Errorf("on the volume: %q %v", got, ok)
	}
	row, err := s.Deps.Files.Get(context.Background(), "maven/maven/"+base+".jar")
	if err != nil || row.SizeBytes != 20 || row.Sha256 != digest("sha256", jar) || *row.Sha1 != digest("sha1", jar) ||
		*row.Md5 != digest("md5", jar) || *row.Sha512 != digest("sha512", jar) || *row.PublishedBy != "ci-run-1" || row.Source != "publish" {
		t.Errorf("row: %+v %v", row, err)
	}
	s.tempIsEmpty()
}

// Checksum files are answered from the stored file: bare hex, no newline.
func TestChecksumsAreDerived(t *testing.T) {
	s := start(t, nil, nil)
	base := "eu/wohlben/qits/checksums/2.1.0/checksums-2.1.0"
	jar := "checksums jar"
	s.mustPut(base+".jar", jar)
	for _, algorithm := range []string{"md5", "sha1", "sha256", "sha512"} {
		res, body := s.get(base + ".jar." + algorithm)
		expect(t, algorithm, res, body, 200, digest(algorithm, jar))
		res, body = s.send("HEAD", base+".jar."+algorithm, s.agent, nil)
		if res.StatusCode != 200 || body != "" || res.Header.Get("Content-Length") != res.Header.Get("Content-Length") || res.ContentLength != int64(len(digest(algorithm, jar))) {
			t.Errorf("HEAD %s: %d %q %d", algorithm, res.StatusCode, body, res.ContentLength)
		}
	}
	// A checksum of a file that is not there is 400, not 404.
	res, body := s.get("eu/wohlben/qits/checksums/9.9.9/checksums-9.9.9.jar.sha1")
	expect(t, "missing", res, body, 400, "no such artifact to take a checksum of: eu/wohlben/qits/checksums/9.9.9/checksums-9.9.9.jar")
	// A checksum of a checksum looks for a stored .sha1 file: there is none.
	res, body = s.get(base + ".jar.sha1.md5")
	expect(t, "nested", res, body, 400, "no such artifact to take a checksum of: "+base+".jar.sha1")
	// ".asc" is an ordinary file.
	res, body = s.get(base + ".jar.asc")
	expect(t, "asc", res, body, 404, "no such artifact: "+base+".jar.asc")
}

// A checksum PUT is checked against the stored file and never stored.
func TestAChecksumPutIsVerifiedAndNotStored(t *testing.T) {
	s := start(t, nil, nil)
	base := "eu/wohlben/qits/verify/1.0.0/verify-1.0.0"
	jar := "verify jar"
	s.mustPut(base+".jar", jar)

	for _, algorithm := range []string{"md5", "sha1", "sha256", "sha512"} {
		res, body := s.put(base+".jar."+algorithm, digest(algorithm, jar))
		expect(t, "a true "+algorithm, res, body, 201, "verified\n")
	}
	res, body := s.put(base+".jar.sha1", "  "+strings.ToUpper(digest("sha1", jar))+"\n")
	expect(t, "upper case with white space", res, body, 201, "verified\n")

	zeros := strings.Repeat("0", 40)
	res, body = s.put(base+".jar.sha1", zeros)
	expect(t, "a false claim", res, body, 400, "the bytes of "+base+".jar do not match their claimed sha1 (claimed "+zeros+", computed "+digest("sha1", jar)+")")
	// The sha1sum format is a mismatch: the whole body is compared.
	claim := digest("sha1", jar) + "  verify-1.0.0.jar"
	res, body = s.put(base+".jar.sha1", claim)
	expect(t, "sha1sum format", res, body, 400, "the bytes of "+base+".jar do not match their claimed sha1 (claimed "+claim+", computed "+digest("sha1", jar)+")")
	res, body = s.put(base+".jar.sha1", " \n")
	expect(t, "an empty claim", res, body, 400, "the sha1 PUT carried no checksum")
	res, body = s.put("eu/wohlben/qits/verify/9.9.9/verify-9.9.9.jar.sha1", zeros)
	expect(t, "no such file", res, body, 400, "no such artifact to take a checksum of: eu/wohlben/qits/verify/9.9.9/verify-9.9.9.jar")
	// Both wrong: the empty claim is named first.
	res, body = s.put("eu/wohlben/qits/verify/9.9.9/verify-9.9.9.jar.sha1", "")
	expect(t, "empty and no file", res, body, 400, "the sha1 PUT carried no checksum")

	if _, ok := s.onVolume(base + ".jar.sha1"); ok {
		t.Error("a checksum was stored")
	}
	if all, _ := maven.ListFiles(context.Background(), s.Pool, "maven"); len(all) != 1 {
		t.Errorf("rows: %+v", all)
	}
}

// The client's own maven-metadata.xml is accepted and dropped; the served
// document is always derived, byte for byte as the Java service writes it.
func TestMetadataIsDerivedAndTheClientsIsDropped(t *testing.T) {
	s := start(t, nil, nil)
	ga := "eu/wohlben/qits/versions"
	res, body := s.get(ga + "/maven-metadata.xml")
	expect(t, "nothing deployed", res, body, 404, "no metadata here: nothing is deployed under "+ga)

	at := time.Date(2026, 8, 2, 12, 45, 1, 0, time.UTC)
	for i, version := range []string{"1.0.0", "1.0.10", "1.0.9"} {
		path := ga + "/" + version + "/versions-" + version + ".jar"
		s.mustPut(path, "jar "+version)
		s.storedAt(path, at.Add(-time.Duration(i)*time.Hour))
	}
	// What mvn deploy sends last: its own merge, naming a version nothing deployed.
	res, body = s.put(ga+"/maven-metadata.xml", "<metadata><versioning><versions><version>9.9.9</version></versions></versioning></metadata>")
	expect(t, "client metadata", res, body, 201, "accepted\n")
	res, body = s.put(ga+"/maven-metadata.xml.sha1", strings.Repeat("0", 40))
	expect(t, "client metadata checksum", res, body, 201, "accepted\n")
	// At any depth, also where no artifact path parses.
	res, body = s.put("maven-metadata.xml", "x")
	expect(t, "client metadata at the root", res, body, 201, "accepted\n")

	want := `<?xml version="1.0" encoding="UTF-8"?>
<metadata>
  <groupId>eu.wohlben.qits</groupId>
  <artifactId>versions</artifactId>
  <versioning>
    <latest>1.0.10</latest>
    <release>1.0.10</release>
    <versions>
      <version>1.0.0</version>
      <version>1.0.9</version>
      <version>1.0.10</version>
    </versions>
    <lastUpdated>20260802124501</lastUpdated>
  </versioning>
</metadata>
`
	for _, method := range []string{"GET", "HEAD"} {
		res, body = s.send(method, ga+"/maven-metadata.xml", s.agent, nil)
		if method == "GET" && body != want {
			t.Fatalf("derived document:\n%s", body)
		}
		if res.StatusCode != 200 || res.Header.Get("Content-Type") != "application/xml; charset=utf-8" || res.ContentLength != int64(len(want)) ||
			res.Header.Get("Etag") != "" || res.Header.Get("Cache-Control") != "" || res.Header.Get("Last-Modified") != "" {
			t.Errorf("%s: %d %v", method, res.StatusCode, res.Header)
		}
	}
	// The checksum files hash the derived document.
	for _, algorithm := range []string{"md5", "sha1", "sha256", "sha512"} {
		res, body = s.get(ga + "/maven-metadata.xml." + algorithm)
		expect(t, "metadata "+algorithm, res, body, 200, digest(algorithm, want))
	}

	// A release directory has no version-level document: a deliberate 404.
	res, body = s.get(ga + "/1.0.0/maven-metadata.xml")
	expect(t, "release directory", res, body, 404, "no metadata here: nothing is deployed under "+ga+"/1.0.0")
	res, body = s.get(ga + "/1.0.0/maven-metadata.xml.sha1")
	expect(t, "release directory checksum", res, body, 404, "no metadata here: nothing is deployed under "+ga+"/1.0.0")
	res, body = s.get("maven-metadata.xml")
	expect(t, "the root", res, body, 404, "no metadata at the repository root: ")
	res, body = s.get("maven-metadata.xml.md5")
	expect(t, "the root's checksum", res, body, 404, "no metadata at the repository root: ")
	// Any directory with files below sub-directories gets a document.
	if res, body = s.get("eu/wohlben/qits/maven-metadata.xml"); res.StatusCode != 200 || !strings.Contains(body, "<groupId>eu.wohlben</groupId>\n  <artifactId>qits</artifactId>") || !strings.Contains(body, "<version>versions</version>") {
		t.Errorf("a group directory: %d %s", res.StatusCode, body)
	}
	// "_" and "%" in a path are not wildcards here (they are in the Java service).
	s.mustPut("g/my_lib/1.0/my_lib-1.0.jar", "a")
	s.mustPut("g/myXlib/2.0/myXlib-2.0.jar", "b")
	if _, body = s.get("g/my_lib/maven-metadata.xml"); strings.Contains(body, "2.0") || !strings.Contains(body, "<version>1.0</version>") {
		t.Errorf("a wildcard leaked:\n%s", body)
	}

	// Nothing of the client's documents was kept.
	if _, ok := s.onVolume(ga + "/maven-metadata.xml"); ok {
		t.Error("the client's metadata was stored")
	}
	s.tempIsEmpty()
}

// Release files are immutable: the same bytes again are a success, other
// bytes are 403 (not 409).
func TestAReleaseIsImmutable(t *testing.T) {
	s := start(t, nil, nil)
	path := "eu/wohlben/qits/immutable/1.0.0/immutable-1.0.0.jar"
	s.mustPut(path, "first")
	before, _ := s.Deps.Files.Get(context.Background(), "maven/maven/"+path)

	res, body := s.put(path, "first")
	expect(t, "the same bytes again", res, body, 201, "stored\n")
	res, body = s.put(path, "second")
	expect(t, "other bytes", res, body, 403, "cannot deploy over the existing "+path+" — version 1.0.0 is immutable here; bump the version")

	after, _ := s.Deps.Files.Get(context.Background(), "maven/maven/"+path)
	if _, got := s.get(path); got != "first" || !after.StoredAt.Time.Equal(before.StoredAt.Time) {
		t.Errorf("the file changed: %q, stored_at %v -> %v", got, before.StoredAt.Time, after.StoredAt.Time)
	}
	s.tempIsEmpty()
}

// Snapshots: a timestamped file is immutable, the literal -SNAPSHOT file
// may be overwritten, and the version-level document lists the timestamped
// files.
func TestSnapshots(t *testing.T) {
	s := start(t, nil, nil)
	dir := "eu/wohlben/qits/snap/1.0.1-SNAPSHOT"

	// Only a literal file: no version-level document, on purpose.
	literal := dir + "/snap-1.0.1-SNAPSHOT.jar"
	s.mustPut(literal, "one")
	res, body := s.get(dir + "/maven-metadata.xml")
	expect(t, "literal only", res, body, 404, "no timestamped snapshots under "+dir+" — resolve the literal -SNAPSHOT filename instead")

	// The literal file is the one path that may be overwritten.
	first, _ := s.Deps.Files.Get(context.Background(), "maven/maven/"+literal)
	time.Sleep(5 * time.Millisecond)
	res, body = s.put(literal, "two")
	expect(t, "overwrite", res, body, 201, "stored\n")
	res, body = s.get(literal)
	if body != "two" || res.Header.Get("Cache-Control") != "no-cache" || res.Header.Get("Etag") != `"`+digest("sha256", "two")+`"` {
		t.Errorf("the literal file: %q %v", body, res.Header)
	}
	second, _ := s.Deps.Files.Get(context.Background(), "maven/maven/"+literal)
	if !second.StoredAt.Time.After(first.StoredAt.Time) {
		t.Error("an overwrite must move stored_at: it feeds <lastUpdated>")
	}
	if got, _ := s.onVolume(literal); got != "two" {
		t.Errorf("on the volume: %q", got)
	}
	if _, sum := s.get(literal + ".sha1"); sum != digest("sha1", "two") {
		t.Errorf("the checksum did not follow the overwrite: %s", sum)
	}

	// Timestamped files.
	at := time.Date(2026, 8, 2, 12, 46, 0, 0, time.UTC)
	for _, name := range []string{"snap-1.0.1-20260802.123456-3.jar", "snap-1.0.1-20260802.123456-3.pom", "snap-1.0.1-20260802.124501-4.jar", "snap-1.0.1-20260802.124501-4-sources.jar", "snap-1.0.1-20260802.124501-4.pom"} {
		s.mustPut(dir+"/"+name, name)
		s.storedAt(dir+"/"+name, at)
	}
	s.storedAt(literal, at.Add(time.Hour)) // a literal file does not count for <lastUpdated>
	want := `<?xml version="1.0" encoding="UTF-8"?>
<metadata>
  <groupId>eu.wohlben.qits</groupId>
  <artifactId>snap</artifactId>
  <version>1.0.1-SNAPSHOT</version>
  <versioning>
    <snapshot>
      <timestamp>20260802.124501</timestamp>
      <buildNumber>4</buildNumber>
    </snapshot>
    <lastUpdated>20260802124600</lastUpdated>
    <snapshotVersions>
      <snapshotVersion>
        <extension>jar</extension>
        <value>1.0.1-20260802.123456-3</value>
        <updated>20260802123456</updated>
      </snapshotVersion>
      <snapshotVersion>
        <extension>pom</extension>
        <value>1.0.1-20260802.123456-3</value>
        <updated>20260802123456</updated>
      </snapshotVersion>
      <snapshotVersion>
        <extension>jar</extension>
        <value>1.0.1-20260802.124501-4</value>
        <updated>20260802124501</updated>
      </snapshotVersion>
      <snapshotVersion>
        <classifier>sources</classifier>
        <extension>jar</extension>
        <value>1.0.1-20260802.124501-4</value>
        <updated>20260802124501</updated>
      </snapshotVersion>
      <snapshotVersion>
        <extension>pom</extension>
        <value>1.0.1-20260802.124501-4</value>
        <updated>20260802124501</updated>
      </snapshotVersion>
    </snapshotVersions>
  </versioning>
</metadata>
`
	if res, body = s.get(dir + "/maven-metadata.xml"); res.StatusCode != 200 || body != want {
		t.Fatalf("version-level document: %d\n%s", res.StatusCode, body)
	}
	res, body = s.get(dir + "/maven-metadata.xml.sha256")
	expect(t, "its checksum", res, body, 200, digest("sha256", want))

	// A timestamped name is unique: other bytes are refused, the same pass.
	stamped := dir + "/snap-1.0.1-20260802.123456-3.jar"
	res, body = s.put(stamped, "snap-1.0.1-20260802.123456-3.jar")
	expect(t, "timestamped, same bytes", res, body, 201, "stored\n")
	res, body = s.put(stamped, "other")
	expect(t, "timestamped, other bytes", res, body, 403, "cannot deploy over the existing "+stamped+
		" — a timestamped snapshot name is unique by construction; different bytes at the same name means the client's clock or build counter collided")
	if res, _ = s.get(stamped); res.Header.Get("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Errorf("timestamped Cache-Control: %q", res.Header.Get("Cache-Control"))
	}

	// The artifact level tells <latest> from <release>.
	s.mustPut("eu/wohlben/qits/snap/1.0.0/snap-1.0.0.jar", "release")
	if _, body = s.get("eu/wohlben/qits/snap/maven-metadata.xml"); !strings.Contains(body, "<latest>1.0.1-SNAPSHOT</latest>\n    <release>1.0.0</release>") {
		t.Errorf("artifact level:\n%s", body)
	}
}

// The route table: what is not HEAD, GET or PUT on a repository path.
func TestRoutesAndRefusals(t *testing.T) {
	s := start(t, nil, nil)
	jar := "eu/wohlben/qits/x/1.0.0/x-1.0.0.jar"

	res, body := s.send("DELETE", jar, s.agent, nil)
	expect(t, "DELETE", res, body, 405, "this maven repository does not implement undeploy")
	res, body = s.send("DELETE", "/artifacts/maven/no-such-repo/a/b", s.agent, nil) // the repository is not looked up
	expect(t, "DELETE, unknown repository", res, body, 405, "this maven repository does not implement undeploy")

	for _, c := range []struct{ method, path string }{
		{"GET", "/artifacts/maven"}, {"GET", "/artifacts/maven/"}, {"GET", "/artifacts/maven/maven"}, {"GET", "/artifacts/maven/maven/"},
		{"POST", "/artifacts/maven/maven/x"}, {"PATCH", mount + jar}, {"OPTIONS", mount + jar},
		{"GET", "/artifacts/maven/Maven/" + jar}, // not a repository name
		{"PUT", "/artifacts/maven/maven"},
	} {
		bearer := s.agent
		if c.method == "PUT" {
			bearer = s.ci
		}
		res, body = s.send(c.method, c.path, bearer, nil)
		expect(t, c.method+" "+c.path, res, body, 404, "not a route this maven repository serves: "+c.path)
	}

	unknown := `no such maven repository 'no-such-repo'; create it with PUT /artifacts/api/repositories/no-such-repo {"type":"maven-packages"} (or "maven-proxy")`
	res, body = s.send("GET", "/artifacts/maven/no-such-repo/"+jar, s.agent, nil)
	expect(t, "GET, unknown repository", res, body, 404, unknown)
	res, body = s.send("PUT", "/artifacts/maven/no-such-repo/"+jar, s.ci, []byte("x"))
	expect(t, "PUT, unknown repository", res, body, 404, unknown)
	// A repository of another type is no maven repository.
	res, body = s.send("GET", "/artifacts/maven/npm/"+jar, s.agent, nil)
	expect(t, "GET, an npm repository", res, body, 404, strings.ReplaceAll(unknown, "no-such-repo", "npm"))

	res, body = s.get(jar)
	expect(t, "a file that is not there", res, body, 404, "no such artifact: "+jar)
	res, body = s.send("HEAD", jar, s.agent, nil)
	if res.StatusCode != 404 || body != "" {
		t.Errorf("HEAD of a file that is not there: %d %q", res.StatusCode, body)
	}

	// Paths that are no artifact path: 400 on a PUT, and nothing is stored.
	for _, path := range []string{"eu/wohlben/qits/misfiled/1.0.0/something-else-1.0.0.jar", "eu/wohlben/lonely.jar", "a/1.0.0/a-1.0.0.jar"} {
		res, body = s.put(path, "x")
		expect(t, "PUT "+path, res, body, 400, "not a maven artifact path: "+path+" — expected <group segments>/<artifact>/<version>/<file> with the file starting with <artifact>-")
	}
	if all, _ := maven.ListFiles(context.Background(), s.Pool, "maven"); len(all) != 0 {
		t.Errorf("something was stored: %+v", all)
	}
	s.tempIsEmpty()
}

// A path cannot leave the repository, however it is spelled.
func TestAPathCannotLeaveTheRepository(t *testing.T) {
	s := start(t, nil, nil)
	for _, path := range []string{
		"/artifacts/maven/maven/../secret",
		"/artifacts/maven/maven/g/a/%2e%2e/%2e%2e/%2e%2e/%2e%2e/secret/a-1.jar",
		"/artifacts/maven/maven/g/a/..%2f..%2f..%2f..%2fsecret/a-1.jar",
		"/artifacts/maven/maven/g/a/1.0/a-1.0%00.jar",
	} {
		req, _ := http.NewRequest("PUT", s.URL+path, strings.NewReader("escaped"))
		req.Header.Set("Authorization", "Bearer "+s.ci)
		res, body := s.Do(t, req)
		if res.StatusCode < 300 || res.StatusCode == 500 {
			t.Errorf("PUT %s: %d %s", path, res.StatusCode, body)
		}
		req, _ = http.NewRequest("GET", s.URL+path, nil)
		req.Header.Set("Authorization", "Bearer "+s.agent)
		if res, body = s.Do(t, req); res.StatusCode < 300 || res.StatusCode == 500 {
			t.Errorf("GET %s: %d %s", path, res.StatusCode, body)
		}
	}
	if all, _ := maven.ListFiles(context.Background(), s.Pool, "maven"); len(all) != 0 {
		t.Errorf("something was stored: %+v", all)
	}
	if _, ok := s.onVolume("../secret"); ok {
		t.Error("a file left the repository")
	}
}

// Only a CI run publishes; the guard refuses before the repository lookup.
func TestOnlyACIRunPublishes(t *testing.T) {
	s := start(t, nil, nil)
	path := "eu/wohlben/qits/guarded/1.0.0/guarded-1.0.0.jar"
	for name, bearer := range map[string]string{"an agent": s.agent, "an admin": s.Idp.Admin(t), "the system": s.Idp.System(t)} {
		res, body := s.send("PUT", path, bearer, []byte("x"))
		if res.StatusCode != 403 || !strings.HasPrefix(body, "only a CI run publishes; ") || !strings.HasSuffix(body, "\n") ||
			res.Header.Get("Content-Type") != "text/plain; charset=utf-8" || res.Header.Get("Www-Authenticate") != "" || !res.Close {
			t.Errorf("%s: %d %q %v", name, res.StatusCode, body, res.Header)
		}
	}
	// Refused before the repository is looked up: 403, not 404.
	if res, _ := s.send("PUT", "/artifacts/maven/no-such-repo/"+path, s.agent, []byte("x")); res.StatusCode != 403 {
		t.Errorf("an agent on an unknown repository: %d", res.StatusCode)
	}
	if res, _ := s.send("PUT", path, "", []byte("x")); res.StatusCode != 401 {
		t.Errorf("no credential: %d", res.StatusCode)
	}
	if res, _ := s.send("GET", path, "", nil); res.StatusCode != 401 {
		t.Errorf("a read with no credential: %d", res.StatusCode)
	}
	if all, _ := maven.ListFiles(context.Background(), s.Pool, "maven"); len(all) != 0 {
		t.Errorf("a refused publish stored something: %+v", all)
	}
}

// The two kinds of 413. This family's cap answers with its sentence; the
// global ceiling answers with no body.
func TestTheTwoKindsOf413(t *testing.T) {
	if config.DefaultLimits().Maven != 512<<20 {
		t.Errorf("the Maven cap is 512M, got %d", config.DefaultLimits().Maven)
	}
	s := start(t, nil, func(c *config.Config) { c.Limits.Maven, c.Limits.Body = 1000, 5000 })
	path := "eu/wohlben/qits/big/1.0.0/big-1.0.0.jar"

	s.mustPut(path, strings.Repeat("x", 1000)) // exactly the cap
	other := "eu/wohlben/qits/big/1.0.1/big-1.0.1.jar"
	res, body := s.put(other, strings.Repeat("x", 1001))
	expect(t, "over the cap", res, body, 413, "Upload exceeds the repository type's size cap of 1000 bytes")
	if !res.Close {
		t.Error("a refused upload closes the connection")
	}
	// The cap holds for the client's metadata too, though it is dropped.
	res, body = s.put("eu/wohlben/qits/big/maven-metadata.xml", strings.Repeat("x", 1001))
	expect(t, "metadata over the cap", res, body, 413, "Upload exceeds the repository type's size cap of 1000 bytes")

	// Over the global ceiling, with a declared length: before any route.
	res, body = s.put(other, strings.Repeat("x", 5001))
	if res.StatusCode != 413 || body != "" || !res.Close {
		t.Errorf("over the ceiling: %d %q", res.StatusCode, body)
	}
	// Over the cap without a declared length (chunked): the family's 413.
	req, _ := http.NewRequest("PUT", s.URL+mount+other, io.NopCloser(strings.NewReader(strings.Repeat("x", 1001))))
	req.Header.Set("Authorization", "Bearer "+s.ci)
	res, body = s.Do(t, req)
	expect(t, "chunked over the cap", res, body, 413, "Upload exceeds the repository type's size cap of 1000 bytes")

	if _, ok := s.onVolume(other); ok {
		t.Error("a refused upload was stored")
	}
	s.tempIsEmpty()
}

// The content hash rides on the release pom PUT only.
func TestContentHash(t *testing.T) {
	s := start(t, nil, nil)
	ctx := context.Background()
	base := "eu/wohlben/qits/hashed/1.0.0/hashed-1.0.0"
	one, two := "v1:sha256:"+strings.Repeat("a", 64), "v1:sha256:"+strings.Repeat("b", 64)
	header := "X-Artifacts-Content-Hash: "

	// A malformed value is 400 on every PUT, and nothing is stored.
	for _, path := range []string{base + ".jar", base + ".pom", base + ".jar.sha1", "eu/wohlben/qits/hashed/maven-metadata.xml"} {
		res, body := s.put(path, "x", header+"sha256:abc")
		expect(t, "malformed on "+path, res, body, 400, "X-Artifacts-Content-Hash 'sha256:abc' is not v<n>:<alg>:<hex>")
	}
	res, body := s.put(base+".pom", "x", header+"V1:sha256:abc")
	expect(t, "upper case", res, body, 400, "X-Artifacts-Content-Hash 'V1:sha256:abc' is not v<n>:<alg>:<hex>")
	if all, _ := maven.ListFiles(ctx, s.Pool, "maven"); len(all) != 0 {
		t.Fatalf("a malformed hash stored something: %+v", all)
	}

	// On a jar it is checked for shape and otherwise ignored.
	res, body = s.put(base+".jar", "jar", header+one)
	expect(t, "on the jar", res, body, 201, "stored\n")
	if _, found, _ := maven.ContentHash(ctx, s.Pool, "maven", "eu.wohlben.qits:hashed", "1.0.0"); found {
		t.Error("a hash on the jar was recorded")
	}
	// On the release pom it is recorded; the first value wins.
	res, body = s.put(base+".pom", "pom", header+one)
	expect(t, "on the pom", res, body, 201, "stored\n")
	if value, found, err := maven.ContentHash(ctx, s.Pool, "maven", "eu.wohlben.qits:hashed", "1.0.0"); !found || value != one || err != nil {
		t.Errorf("recorded: %q %v %v", value, found, err)
	}
	res, body = s.put(base+".pom", "pom", header+one)
	expect(t, "the same again", res, body, 201, "stored\n")
	res, body = s.put(base+".pom", "pom", header+two)
	expect(t, "another value", res, body, 409, "eu.wohlben.qits:hashed@1.0.0 already records content hash "+one+"; this upload says "+two)
	// Without the header nothing is asked of the ledger.
	res, body = s.put(base+".pom", "pom")
	expect(t, "no header", res, body, 201, "stored\n")

	// The 409 comes after the pom is stored.
	late := "eu/wohlben/qits/hashed/2.0.0/hashed-2.0.0.pom"
	s.mustPut(late, "pom 2")
	if _, err := s.Pool.Exec(ctx, "insert into contenthash_entry (repository, ecosystem, package_name, version, value) values ('maven', 'maven', 'eu.wohlben.qits:hashed', '3.0.0', $1)", one); err != nil {
		t.Fatal(err)
	}
	res, body = s.put("eu/wohlben/qits/hashed/3.0.0/hashed-3.0.0.pom", "pom 3", header+two)
	expect(t, "conflict on a first deploy", res, body, 409, "eu.wohlben.qits:hashed@3.0.0 already records content hash "+one+"; this upload says "+two)
	if _, got := s.get("eu/wohlben/qits/hashed/3.0.0/hashed-3.0.0.pom"); got != "pom 3" {
		t.Errorf("the pom of the 409 is not stored: %q", got)
	}

	// A snapshot pom and a classified file record nothing.
	s.put("eu/wohlben/qits/hashed/4.0-SNAPSHOT/hashed-4.0-SNAPSHOT.pom", "pom", header+one)
	s.put("eu/wohlben/qits/hashed/5.0/hashed-5.0-sources.pom", "pom", header+one)
	keys, _ := maven.ContentHashKeys(ctx, s.Pool, "maven")
	if len(keys) != 2 {
		t.Errorf("ledger rows: %+v", keys)
	}
}

// A GET or HEAD of a file is an access, at most once an hour; the derived
// documents and checksums are not.
func TestAccessTracking(t *testing.T) {
	s := start(t, nil, nil)
	ctx := context.Background()
	base := "eu/wohlben/qits/access/1.0.0/access-1.0.0"
	s.mustPut(base+".jar", "jar")
	accessed := func() (time.Time, bool) {
		row, err := s.Deps.Files.Get(ctx, "maven/maven/"+base+".jar")
		if err != nil {
			t.Fatal(err)
		}
		return row.AccessedAt.Time, row.AccessedAt.Valid
	}
	s.put(base+".jar.sha1", digest("sha1", "jar"))
	s.get("eu/wohlben/qits/access/maven-metadata.xml")
	s.get(base + ".jar.sha1")
	if _, was := accessed(); was {
		t.Fatal("a deploy, a derived document or a checksum counted as an access")
	}
	s.send("HEAD", base+".jar", s.agent, nil)
	first, was := accessed()
	if !was {
		t.Fatal("a HEAD of the file must count")
	}
	s.get(base + ".jar")
	if again, _ := accessed(); !again.Equal(first) {
		t.Error("writes are one per file per hour")
	}
}

// The repository list counts files, and the bytes of distinct contents.
func TestRepositoryFigures(t *testing.T) {
	s := start(t, nil, nil)
	s.mustPut("g/a/1.0/a-1.0.jar", "same bytes")
	s.mustPut("g/a/1.0/a-1.0-copy.jar", "same bytes")
	s.mustPut("g/a/1.0/a-1.0.pom", "pom")
	items, size, err := s.Deps.CounterOf(repositories.MavenPackages.Key)(context.Background(), "maven")
	if err != nil || items != 3 || size != int64(len("same bytes")+len("pom")) {
		t.Errorf("got %d items, %d bytes, %v", items, size, err)
	}
}
