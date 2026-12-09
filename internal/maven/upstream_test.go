package maven_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/maven"
)

// javaService is a Java artifact service for the tests: files of the
// repository "maven", its maven-metadata.xml documents and its content
// hashes, answered in the Java service's shapes.
type javaService struct {
	mu sync.Mutex
	// files and metadata are keyed by the repository-relative path.
	files, metadata map[string]string
	// hashes are keyed by <groupId:artifactId>@<version>.
	hashes map[string]string
	// fail, when set, is the status of every answer.
	fail int
	// hashFail, when set, is the status of every content-hash answer.
	hashFail int
	// short makes a file's body end before its Content-Length.
	short bool
	// requests counts by "<METHOD> <path>"; credentials are the
	// Authorization headers seen.
	requests    map[string]int
	credentials map[string]bool
}

func newJava() *javaService {
	return &javaService{files: map[string]string{}, metadata: map[string]string{}, hashes: map[string]string{},
		requests: map[string]int{}, credentials: map[string]bool{}}
}

func (j *javaService) count(method, path string) int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.requests[method+" "+path]
}

func (j *javaService) set(change func()) {
	j.mu.Lock()
	defer j.mu.Unlock()
	change()
}

func (j *javaService) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	j.mu.Lock()
	defer j.mu.Unlock()
	text := func(status int, body string) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
	j.credentials[r.Header.Get("Authorization")] = true
	if r.Method != "GET" && r.Method != "HEAD" {
		text(500, "a write went upstream")
		return
	}
	if j.fail != 0 {
		text(j.fail, "internal maven repository error: PersistenceException")
		return
	}
	if rest, ok := strings.CutPrefix(r.URL.Path, "/artifacts/content-hashes/maven/"); ok {
		name, version, _ := strings.Cut(rest, "/-/")
		j.requests[r.Method+" content-hash "+name+"@"+version]++
		if j.hashFail != 0 {
			text(j.hashFail, "internal content-hash store error")
			return
		}
		value, recorded := j.hashes[name+"@"+version]
		if !recorded {
			text(404, "no such version: maven "+name+"@"+version)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write([]byte(`{"ecosystem":"maven","name":"` + name + `","version":"` + version + `","contentHash":"` + value + `"}`))
		return
	}
	path, ok := strings.CutPrefix(r.URL.Path, mount)
	if !ok {
		text(404, "not a route this maven repository serves: "+r.URL.Path)
		return
	}
	j.requests[r.Method+" "+path]++
	if strings.HasSuffix(path, "/maven-metadata.xml") {
		doc, ok := j.metadata[path]
		if !ok {
			text(404, "no metadata here: nothing is deployed under "+strings.TrimSuffix(path, "/maven-metadata.xml"))
			return
		}
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		_, _ = w.Write([]byte(doc))
		return
	}
	for _, algorithm := range []string{"md5", "sha1", "sha256", "sha512"} {
		if referenced, ok := strings.CutSuffix(path, "."+algorithm); ok {
			if content, ok := j.files[referenced]; ok {
				text(200, digest(algorithm, content))
			} else {
				text(400, "no such artifact to take a checksum of: "+referenced)
			}
			return
		}
	}
	content, ok := j.files[path]
	if !ok {
		text(404, "no such artifact: "+path)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", itoa(len(content)))
	w.Header().Set("ETag", `"`+digest("sha256", content)+`"`)
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	if r.Method == "HEAD" {
		return
	}
	if j.short {
		_, _ = w.Write([]byte(content[:len(content)/2]))
		panic(http.ErrAbortHandler) // the connection ends in the middle of the body
	}
	_, _ = w.Write([]byte(content))
}

func itoa(n int) string { return strconv.Itoa(n) }

// waitForRow waits until a copied file has its row: the copy is committed
// just after the answer's last byte.
func (s *service) waitForRow(path string) {
	s.t.Helper()
	for range 300 {
		if _, err := s.Deps.Files.Get(context.Background(), "maven/maven/"+path); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	s.t.Fatalf("%s was not stored", path)
}

// A file that only the Java service has is copied on its first read; the
// second read is local.
func TestCopyOnRead(t *testing.T) {
	java := newJava()
	path := "eu/wohlben/qits/old/1.0.0/old-1.0.0.jar"
	java.files[path] = "bytes from the java store"
	s := start(t, java, nil)

	// HEAD: the Java service's headers, and nothing is stored.
	res, body := s.send("HEAD", path, s.agent, nil)
	if res.StatusCode != 200 || body != "" || res.ContentLength != 25 || res.Header.Get("Etag") != `"`+digest("sha256", java.files[path])+`"` || res.Header.Get("X-Qits-Upstream") != "java" {
		t.Errorf("HEAD: %d %v", res.StatusCode, res.Header)
	}
	if all, _ := maven.ListFiles(context.Background(), s.Pool, "maven"); len(all) != 0 {
		t.Fatalf("a HEAD stored something: %+v", all)
	}

	res, body = s.get(path)
	if res.StatusCode != 200 || body != java.files[path] || res.Header.Get("X-Qits-Upstream") != "java" ||
		res.Header.Get("Content-Type") != "application/octet-stream" || res.Header.Get("Cache-Control") != "public, max-age=31536000, immutable" ||
		res.Header.Get("Etag") != `"`+digest("sha256", body)+`"` {
		t.Fatalf("the first read: %d %q %v", res.StatusCode, body, res.Header)
	}
	// The service's own bearer goes there, never the caller's.
	if !java.credentials["Bearer "+s.Idp.Own(t)] || java.credentials["Bearer "+s.agent] {
		t.Error("the Java service did not get the service's own bearer, or got the caller's")
	}
	s.waitForRow(path)

	res, body = s.get(path)
	if res.StatusCode != 200 || body != java.files[path] || res.Header.Get("X-Qits-Upstream") != "" || java.count("GET", path) != 1 ||
		res.Header.Get("Etag") != `"`+digest("sha256", body)+`"` || res.Header.Get("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Errorf("the second read: %d %q %v (GETs upstream: %d)", res.StatusCode, body, res.Header, java.count("GET", path))
	}
	if got, ok := s.onVolume(path); !ok || got != java.files[path] {
		t.Errorf("on the volume: %q %v", got, ok)
	}
	all, _ := maven.ListFiles(context.Background(), s.Pool, "maven")
	if len(all) != 1 || all[0].Source != "upstream" || all[0].GroupID != "eu.wohlben.qits" || all[0].ArtifactID != "old" || all[0].Version != "1.0.0" {
		t.Errorf("the copied row: %+v", all)
	}
	// The checksum of the copy is local too.
	before := java.count("GET", path+".sha1")
	if _, sum := s.get(path + ".sha1"); sum != digest("sha1", java.files[path]) || java.count("GET", path+".sha1") != before {
		t.Errorf("checksum of the copy: %s", sum)
	}

	// Absent here and there: this family's own 404.
	res, body = s.get("eu/wohlben/qits/old/9.9.9/old-9.9.9.jar")
	expect(t, "absent everywhere", res, body, 404, "no such artifact: eu/wohlben/qits/old/9.9.9/old-9.9.9.jar")
	s.tempIsEmpty()
}

// A Java service that fails is never "not there": reads answer 502, a
// publish that cannot check for an existing file is refused, nothing is stored.
func TestAFailingJavaServiceIsNotAnAbsence(t *testing.T) {
	java := newJava()
	java.fail = 500
	s := start(t, java, nil)
	path := "eu/wohlben/qits/down/1.0.0/down-1.0.0.jar"

	res, body := s.get(path)
	expect(t, "GET", res, body, 502, "the Java artifact service could not answer for "+path)
	res, body = s.get("eu/wohlben/qits/down/maven-metadata.xml")
	expect(t, "metadata", res, body, 502, "the Java artifact service could not answer for eu/wohlben/qits/down/maven-metadata.xml")
	res, body = s.get("eu/wohlben/qits/down/maven-metadata.xml.sha1")
	expect(t, "metadata checksum", res, body, 502, "the Java artifact service could not answer for eu/wohlben/qits/down/maven-metadata.xml")
	res, body = s.get(path + ".sha1")
	expect(t, "checksum", res, body, 502, "the Java artifact service could not answer for "+path)
	res, body = s.put(path, "new bytes")
	expect(t, "PUT", res, body, 502, "cannot tell whether "+path+" is already in the Java artifact service: it did not answer. Nothing was stored; try again later.")
	// A literal -SNAPSHOT file may be overwritten whatever is there: no question to ask.
	res, body = s.put("eu/wohlben/qits/down/1.0-SNAPSHOT/down-1.0-SNAPSHOT.jar", "moving")
	expect(t, "PUT of a literal snapshot", res, body, 201, "stored\n")
	// The Java service refuses the caller: the same refusal here.
	java.set(func() { java.fail = 403 })
	if res, _ = s.get(path); res.StatusCode != 403 {
		t.Errorf("a refused credential: %d", res.StatusCode)
	}

	if all, _ := maven.ListFiles(context.Background(), s.Pool, "maven"); len(all) != 1 {
		t.Errorf("stored: %+v", all)
	}
	s.tempIsEmpty()
}

// A body that breaks on its way from the Java service leaves nothing; the
// next read copies the file.
func TestABrokenJavaBodyLeavesNothing(t *testing.T) {
	java := newJava()
	path := "eu/wohlben/qits/broken/1.0.0/broken-1.0.0.jar"
	java.files[path] = strings.Repeat("0123456789", 5000)
	java.short = true
	s := start(t, java, nil)

	req, _ := http.NewRequest("GET", s.URL+mount+path, nil)
	req.Header.Set("Authorization", "Bearer "+s.agent)
	res, err := http.DefaultClient.Do(req)
	if err == nil {
		raw, readErr := io.ReadAll(res.Body)
		res.Body.Close()
		if readErr == nil && len(raw) == len(java.files[path]) {
			t.Fatal("a broken body looked complete to the client")
		}
		if readErr == nil {
			readErr = errors.New("a short body")
		}
		t.Logf("the client saw: %v", readErr)
	}
	time.Sleep(100 * time.Millisecond)
	if all, _ := maven.ListFiles(context.Background(), s.Pool, "maven"); len(all) != 0 {
		t.Fatalf("a broken body was stored: %+v", all)
	}
	if _, ok := s.onVolume(path); ok {
		t.Fatal("a broken body is on the volume")
	}
	s.tempIsEmpty()

	java.set(func() { java.short = false })
	if res, body := s.get(path); res.StatusCode != 200 || body != java.files[path] {
		t.Fatalf("the next read: %d", res.StatusCode)
	}
	s.waitForRow(path)
}

// A release that is only in the Java store is present: other bytes are
// refused, the same bytes are accepted and are local afterwards.
func TestAJavaOnlyFileIsPresentForAPublish(t *testing.T) {
	java := newJava()
	jar := "eu/wohlben/qits/held/1.0.0/held-1.0.0.jar"
	stamped := "eu/wohlben/qits/held/2.0-SNAPSHOT/held-2.0-20260802.123456-1.jar"
	java.files[jar], java.files[stamped] = "the java bytes", "the stamped bytes"
	s := start(t, java, nil)

	res, body := s.put(jar, "other bytes")
	expect(t, "other bytes", res, body, 403, "cannot deploy over the existing "+jar+" — version 1.0.0 is immutable here; bump the version")
	res, body = s.put(stamped, "other bytes")
	expect(t, "other bytes, timestamped", res, body, 403, "cannot deploy over the existing "+stamped+
		" — a timestamped snapshot name is unique by construction; different bytes at the same name means the client's clock or build counter collided")
	if all, _ := maven.ListFiles(context.Background(), s.Pool, "maven"); len(all) != 0 || java.count("HEAD", jar) != 1 {
		t.Fatalf("a refused publish stored something: %+v (HEADs %d)", all, java.count("HEAD", jar))
	}

	// A checksum PUT for a file that is only in the Java store is checked there.
	res, body = s.put(jar+".sha1", digest("sha1", "the java bytes"))
	expect(t, "checksum of a java-only file", res, body, 201, "verified\n")
	res, body = s.put(jar+".sha1", digest("sha1", "other bytes"))
	expect(t, "wrong checksum of a java-only file", res, body, 400, "the bytes of "+jar+" do not match their claimed sha1 (claimed "+
		digest("sha1", "other bytes")+", computed "+digest("sha1", "the java bytes")+")")
	res, body = s.get(jar + ".sha256")
	expect(t, "GET checksum of a java-only file", res, body, 200, digest("sha256", "the java bytes"))
	res, body = s.get("eu/wohlben/qits/held/9.9.9/held-9.9.9.jar.sha1")
	expect(t, "GET checksum, absent everywhere", res, body, 400, "no such artifact to take a checksum of: eu/wohlben/qits/held/9.9.9/held-9.9.9.jar")

	res, body = s.put(jar, "the java bytes")
	expect(t, "the same bytes", res, body, 201, "stored\n")
	heads := java.count("HEAD", jar)
	if got, ok := s.onVolume(jar); !ok || got != "the java bytes" {
		t.Errorf("the same bytes are not local: %q %v", got, ok)
	}
	// Local now: the Java service is not asked again.
	res, body = s.put(jar, "other bytes")
	expect(t, "other bytes, local", res, body, 403, "cannot deploy over the existing "+jar+" — version 1.0.0 is immutable here; bump the version")
	if res, body = s.get(jar); body != "the java bytes" || res.Header.Get("X-Qits-Upstream") != "" || java.count("HEAD", jar) != heads || java.count("GET", jar) != 0 {
		t.Errorf("after the publish: %q, upstream %q", body, res.Header.Get("X-Qits-Upstream"))
	}
	// A new version is asked for once and stored.
	res, body = s.put("eu/wohlben/qits/held/1.1.0/held-1.1.0.jar", "new")
	expect(t, "a new version", res, body, 201, "stored\n")
	for credential := range java.credentials {
		if credential != "Bearer "+s.Idp.Own(t) {
			t.Errorf("a credential that is not the service's own went upstream: %.20s", credential)
		}
	}
	s.tempIsEmpty()
}

const javaArtifactMetadata = `<?xml version="1.0" encoding="UTF-8"?>
<metadata>
  <groupId>eu.wohlben.qits</groupId>
  <artifactId>both</artifactId>
  <versioning>
    <latest>1.1.0</latest>
    <release>1.1.0</release>
    <versions>
      <version>1.0.0</version>
      <version>1.1.0</version>
    </versions>
    <lastUpdated>20260601101500</lastUpdated>
  </versioning>
</metadata>
`

// During the migration maven-metadata.xml lists the versions of both
// stores, and its checksum files hash what is served.
func TestMetadataListsBothStores(t *testing.T) {
	java := newJava()
	ga := "eu/wohlben/qits/both"
	java.metadata[ga+"/maven-metadata.xml"] = javaArtifactMetadata
	s := start(t, java, nil)

	// Nothing local: the Java document, byte for byte.
	res, body := s.get(ga + "/maven-metadata.xml")
	if res.StatusCode != 200 || body != javaArtifactMetadata || res.Header.Get("Content-Type") != "application/xml; charset=utf-8" {
		t.Fatalf("java only: %d\n%s", res.StatusCode, body)
	}
	res, body = s.get(ga + "/maven-metadata.xml.sha1")
	expect(t, "java only, checksum", res, body, 200, digest("sha1", javaArtifactMetadata))

	// A version published here, and one that is in both stores.
	s.mustPut(ga+"/2.0.0/both-2.0.0.jar", "new")
	s.mustPut(ga+"/1.1.0/both-1.1.0-sources.jar", "also here")
	s.storedAt(ga+"/2.0.0/both-2.0.0.jar", time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC))
	s.storedAt(ga+"/1.1.0/both-1.1.0-sources.jar", time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC))
	want := `<?xml version="1.0" encoding="UTF-8"?>
<metadata>
  <groupId>eu.wohlben.qits</groupId>
  <artifactId>both</artifactId>
  <versioning>
    <latest>2.0.0</latest>
    <release>2.0.0</release>
    <versions>
      <version>1.0.0</version>
      <version>1.1.0</version>
      <version>2.0.0</version>
    </versions>
    <lastUpdated>20261208090000</lastUpdated>
  </versioning>
</metadata>
`
	if res, body = s.get(ga + "/maven-metadata.xml"); res.StatusCode != 200 || body != want {
		t.Fatalf("both stores: %d\n%s", res.StatusCode, body)
	}
	res, body = s.get(ga + "/maven-metadata.xml.sha256")
	expect(t, "both stores, checksum", res, body, 200, digest("sha256", want))

	// The Java document is newer than every local file: its lastUpdated stays.
	s.storedAt(ga+"/2.0.0/both-2.0.0.jar", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	s.storedAt(ga+"/1.1.0/both-1.1.0-sources.jar", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	if _, body = s.get(ga + "/maven-metadata.xml"); !strings.Contains(body, "<lastUpdated>20260601101500</lastUpdated>") {
		t.Errorf("lastUpdated went back:\n%s", body)
	}

	// Only local (the Java service has no document): the local rows alone.
	s.mustPut("eu/wohlben/qits/fresh/1.0.0/fresh-1.0.0.jar", "fresh")
	if res, body = s.get("eu/wohlben/qits/fresh/maven-metadata.xml"); res.StatusCode != 200 || !strings.Contains(body, "<versions>\n      <version>1.0.0</version>\n    </versions>") {
		t.Errorf("local only: %d\n%s", res.StatusCode, body)
	}
	// In neither store.
	res, body = s.get("eu/wohlben/qits/none/maven-metadata.xml")
	expect(t, "in neither store", res, body, 404, "no metadata here: nothing is deployed under eu/wohlben/qits/none")

	// A Java answer that is no metadata document is not merged: the local
	// versions alone.
	java.set(func() { java.metadata[ga+"/maven-metadata.xml"] = "<html>an error page</html>" })
	if res, body = s.get(ga + "/maven-metadata.xml"); res.StatusCode != 200 || strings.Contains(body, "html") {
		t.Errorf("a broken java document: %d\n%s", res.StatusCode, body)
	}
}

// The version-level document of a snapshot lists the timestamped files of
// both stores.
func TestSnapshotMetadataListsBothStores(t *testing.T) {
	java := newJava()
	dir := "eu/wohlben/qits/both/1.0.1-SNAPSHOT"
	javaDocument := `<?xml version="1.0" encoding="UTF-8"?>
<metadata>
  <groupId>eu.wohlben.qits</groupId>
  <artifactId>both</artifactId>
  <version>1.0.1-SNAPSHOT</version>
  <versioning>
    <snapshot>
      <timestamp>20260802.123456</timestamp>
      <buildNumber>3</buildNumber>
    </snapshot>
    <lastUpdated>20260802123500</lastUpdated>
    <snapshotVersions>
      <snapshotVersion>
        <extension>jar</extension>
        <value>1.0.1-20260802.123456-3</value>
        <updated>20260802123456</updated>
      </snapshotVersion>
      <snapshotVersion>
        <classifier>sources</classifier>
        <extension>jar</extension>
        <value>1.0.1-20260802.123456-3</value>
        <updated>20260802123456</updated>
      </snapshotVersion>
    </snapshotVersions>
  </versioning>
</metadata>
`
	java.metadata[dir+"/maven-metadata.xml"] = javaDocument
	s := start(t, java, nil)
	if _, body := s.get(dir + "/maven-metadata.xml"); body != javaDocument {
		t.Fatalf("java only:\n%s", body)
	}
	// A literal file alone adds nothing: still the Java document.
	s.mustPut(dir+"/both-1.0.1-SNAPSHOT.jar", "literal")
	if _, body := s.get(dir + "/maven-metadata.xml"); body != javaDocument {
		t.Fatalf("java and a literal file:\n%s", body)
	}
	s.mustPut(dir+"/both-1.0.1-20260803.010203-4.jar", "newer")
	s.storedAt(dir+"/both-1.0.1-20260803.010203-4.jar", time.Date(2026, 8, 3, 1, 2, 4, 0, time.UTC))
	want := strings.NewReplacer(
		"<timestamp>20260802.123456</timestamp>\n      <buildNumber>3</buildNumber>", "<timestamp>20260803.010203</timestamp>\n      <buildNumber>4</buildNumber>",
		"<lastUpdated>20260802123500</lastUpdated>", "<lastUpdated>20260803010204</lastUpdated>",
		"    </snapshotVersions>", "      <snapshotVersion>\n        <extension>jar</extension>\n        <value>1.0.1-20260803.010203-4</value>\n        <updated>20260803010203</updated>\n      </snapshotVersion>\n    </snapshotVersions>",
	).Replace(javaDocument)
	if res, body := s.get(dir + "/maven-metadata.xml"); res.StatusCode != 200 || body != want {
		t.Fatalf("both stores: %d\n%s", res.StatusCode, body)
	}
}

// A content hash that the Java service recorded was first: another value
// is the 409, the same value passes and is kept here.
func TestContentHashOfTheJavaStore(t *testing.T) {
	java := newJava()
	one, two := "v1:sha256:"+strings.Repeat("a", 64), "v1:sha256:"+strings.Repeat("b", 64)
	thePom := "eu/wohlben/qits/hashed/1.0.0/hashed-1.0.0.pom"
	java.files[thePom] = "the pom"
	java.hashes["eu.wohlben.qits:hashed@1.0.0"] = one
	s := start(t, java, nil)

	res, body := s.put(thePom, "the pom", "X-Artifacts-Content-Hash: "+two)
	expect(t, "another value", res, body, 409, "eu.wohlben.qits:hashed@1.0.0 already records content hash "+one+"; this upload says "+two)
	if value, found, _ := maven.ContentHash(context.Background(), s.Pool, "maven", "eu.wohlben.qits:hashed", "1.0.0"); !found || value != one {
		t.Errorf("the Java service's value was not kept: %q %v", value, found)
	}
	res, body = s.put(thePom, "the pom", "X-Artifacts-Content-Hash: "+one)
	expect(t, "the same value", res, body, 201, "stored\n")
	if java.count("GET", "content-hash eu.wohlben.qits:hashed@1.0.0") != 1 {
		t.Errorf("the Java service was asked %d times", java.count("GET", "content-hash eu.wohlben.qits:hashed@1.0.0"))
	}
	// A version the Java service does not know: the upload's value is first.
	res, body = s.put("eu/wohlben/qits/hashed/2.0.0/hashed-2.0.0.pom", "pom 2", "X-Artifacts-Content-Hash: "+two)
	expect(t, "a new version", res, body, 201, "stored\n")
	if value, _, _ := maven.ContentHash(context.Background(), s.Pool, "maven", "eu.wohlben.qits:hashed", "2.0.0"); value != two {
		t.Errorf("a new version's hash: %q", value)
	}
	// The Java service cannot answer: the pom is stored, the hash is not decided.
	java.set(func() { java.fail = 500 })
	s.Pool.Exec(context.Background(), "delete from contenthash_entry where version = '2.0.0'")
	res, body = s.put("eu/wohlben/qits/hashed/2.0.0/hashed-2.0.0.pom", "pom 2", "X-Artifacts-Content-Hash: "+two)
	expect(t, "the Java service fails", res, body, 502, "the Java artifact service could not answer for the content hash of eu.wohlben.qits:hashed@2.0.0")
}
