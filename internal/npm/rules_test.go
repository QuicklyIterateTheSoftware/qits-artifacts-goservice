package npm

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/config"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/contenthash"
)

const immutableSentence = " — published versions are immutable; bump the version"

func TestRoutesOutsideTheRegistry(t *testing.T) {
	c := newClient(t, start(t, nil, nil))
	c.mustPublish(doc("left-pad", "1.0.0"))

	// Ping: {} for an npm repository; the query is ignored.
	for _, method := range []string{"GET", "HEAD"} {
		res, body := c.do(method, Mount+"/npm/-/ping?write=true", c.any, "")
		if res.StatusCode != 200 || res.Header.Get("Content-Type") != jsonType || res.Header.Get("Content-Length") != "2" ||
			(method == "GET" && body != "{}") || (method == "HEAD" && body != "") {
			t.Errorf("%s ping: %d %q %v", method, res.StatusCode, body, res.Header)
		}
	}
	// What this registry does not serve is a JSON 404, never a page.
	notServed := []string{
		"GET /npm/-/v1/search?text=x", "POST /npm/-/npm/v1/security/audits/quick", "POST /npm/-/npm/v1/security/advisories/bulk",
		"GET /npm/-/whoami", "PUT /npm/-/user/org.couchdb.user:x", "POST /npm/-/v1/login", "POST /npm/left-pad",
		"HEAD /npm/-/package/left-pad/dist-tags", "GET /npm/left-pad/", "GET /npm/-/package/left-pad/dist-tags/latest",
		"GET /npm", "GET /npm/", "GET ", "GET /", "PUT /npm/left-pad/-/left-pad-1.0.0.tgz", "GET /npm/.hidden", "GET /NPM/left-pad",
	}
	for _, line := range notServed {
		method, path, _ := strings.Cut(line, " ")
		bearer := c.any
		if method == "PUT" {
			bearer = c.ci
		}
		res, body := c.do(method, Mount+path, bearer, "")
		if res.StatusCode != 404 {
			t.Errorf("%s: %d %s", line, res.StatusCode, body)
			continue
		}
		if method == "HEAD" {
			continue
		}
		want, _, _ := strings.Cut(Mount+path, "?")
		if got := errorOf(t, res, body); got != "not a route this npm registry serves: "+want {
			t.Errorf("%s: %q", line, got)
		}
	}
	// DELETE is 405 everywhere under the mount, with no Allow header.
	for _, path := range []string{"/npm/left-pad", "/npm/-/package/left-pad/dist-tags/main", "/npm/left-pad/-/left-pad-1.0.0.tgz", "/x", ""} {
		res, body := c.do("DELETE", Mount+path, c.ci, "")
		if res.StatusCode != 405 || errorOf(t, res, body) != "this registry does not implement unpublish" || res.Header.Get("Allow") != "" {
			t.Errorf("DELETE %s: %d %s", path, res.StatusCode, body)
		}
	}
	// An unknown repository, and a repository of another type.
	for _, repo := range []string{"nope", "maven", "ci-screenshots"} {
		want := "no such npm repository '" + repo + "'; create it with PUT /artifacts/api/repositories/" + repo + ` {"type":"npm-packages"} (or "npm-proxy")`
		for _, line := range []string{"GET /" + repo + "/left-pad", "GET /" + repo + "/-/ping", "GET /" + repo + "/left-pad/-/left-pad-1.0.0.tgz",
			"GET /" + repo + "/-/package/left-pad/dist-tags", "PUT /" + repo + "/left-pad", "PUT /" + repo + "/-/package/left-pad/dist-tags/x"} {
			method, path, _ := strings.Cut(line, " ")
			bearer, body := c.any, ""
			if method == "PUT" {
				bearer, body = c.ci, doc("left-pad", "1.0.0").String()
			}
			res, answer := c.do(method, Mount+path, bearer, body)
			if res.StatusCode != 404 || errorOf(t, res, answer) != want {
				t.Errorf("%s: %d %s", line, res.StatusCode, answer)
			}
		}
	}
	// The repository list counts packages and distinct tarball bytes.
	c.mustPublish(doc("left-pad", "1.0.1").with(contractTarball("left-pad", "1.0.0"))) // the same bytes under another version
	c.mustPublish(doc("@s/other", "1.0.0"))
	items, size, err := c.env.Deps.CounterOf("NPM_PACKAGES")(t.Context(), "npm")
	want := int64(len(contractTarball("left-pad", "1.0.0")) + len(contractTarball("@s/other", "1.0.0")))
	if err != nil || items != 2 || size != want {
		t.Errorf("counter: %d items, %d bytes (want 2, %d), %v", items, size, want, err)
	}
}

func TestOnlyACIRunPublishes(t *testing.T) {
	c := newClient(t, start(t, nil, nil))
	body := doc("guarded", "1.0.0").String()
	cases := []struct {
		name, bearer string
		status       int
		want         string
	}{
		{"an agent", c.any, 403, "only a CI run publishes; "},
		{"an admin", c.env.Idp.Admin(t), 403, "only a CI run publishes; "},
		{"a service", c.env.Idp.System(t), 403, "only a CI run publishes; "},
	}
	for _, tc := range cases {
		for _, path := range []string{"/npm/guarded", "/npm/-/package/guarded/dist-tags/latest"} {
			res, answer := c.do("PUT", Mount+path, tc.bearer, body)
			var e map[string]string
			_ = jsonUnmarshal(answer, &e)
			if res.StatusCode != tc.status || !strings.HasPrefix(e["error"], tc.want) || res.Header.Get("Content-Type") != "application/json" ||
				res.Header.Get("WWW-Authenticate") != "" || !res.Close {
				t.Errorf("%s on %s: %d %s %v", tc.name, path, res.StatusCode, answer, res.Header)
			}
		}
	}
	// Nothing was stored, and a read needs no role.
	if res, _ := c.get("/npm/guarded"); res.StatusCode != 404 {
		t.Errorf("a refused publish stored something: %d", res.StatusCode)
	}
	if entries, _ := os.ReadDir(filepath.Join(c.env.Data, "npm")); len(entries) != 0 {
		t.Errorf("files after refused publishes: %v", entries)
	}
}

func TestPublishChecks(t *testing.T) {
	c := newClient(t, start(t, nil, nil))
	tarball := contractTarball("p", "1.0.0")
	good := doc("p", "1.0.0")
	attachment := `"_attachments":{` + good.attachmentJSON() + `}`
	versions := `"versions":{"1.0.0":` + good.versionJSON() + `}`
	cases := []struct {
		name, body string
		status     int
		want       string
		headers    []string
	}{
		{"not JSON", `{"name":`, 400, "the publish document is not valid JSON", nil},
		{"white space only", "  \n", 400, "the publish document is not a JSON object", nil},
		{"an array", `[1,2]`, 400, "the publish document is not a JSON object", nil},
		{"a string", `"p"`, 400, "the publish document is not a JSON object", nil},
		{"another name", `{"name":"q",` + versions + `,` + attachment + `}`, 400, "the document names q but was PUT under p", nil},
		{"no versions", `{"name":"p",` + attachment + `}`, 400, "the publish document carries no versions", nil},
		{"empty versions", `{"versions":{},` + attachment + `}`, 400, "the publish document carries no versions", nil},
		{"versions is an array", `{"versions":[1],` + attachment + `}`, 400, "the publish document carries no versions", nil},
		{"the manifest is a string", `{"versions":{"1.0.0":"x"},` + attachment + `}`, 400, "the manifest for 1.0.0 is not a JSON object", nil},
		{"no attachments", `{` + versions + `}`, 400, "the publish document carries no _attachments", nil},
		{"empty attachments", `{` + versions + `,"_attachments":{}}`, 400, "the publish document carries no _attachments", nil},
		{"no attachment for the version", `{` + versions + `,"_attachments":{"a.tgz":{"data":"YQ=="},"b.tgz":{"data":"YQ=="}}}`, 400, "no attachment for version 1.0.0", nil},
		{"the attachment is a string", `{` + versions + `,"_attachments":{"p-1.0.0.tgz":"YQ=="}}`, 400, "no attachment for version 1.0.0", nil},
		{"no data", `{` + versions + `,"_attachments":{"p-1.0.0.tgz":{"length":1}}}`, 400, "the attachment for version 1.0.0 carries no data", nil},
		{"blank data", `{` + versions + `,"_attachments":{"p-1.0.0.tgz":{"data":" \n"}}}`, 400, "the attachment for version 1.0.0 carries no data", nil},
		{"data is not a string", `{` + versions + `,"_attachments":{"p-1.0.0.tgz":{"data":{}}}}`, 400, "the attachment for version 1.0.0 carries no data", nil},
		{"data is not base64", `{` + versions + `,"_attachments":{"p-1.0.0.tgz":{"data":"abcde"}}}`, 400, "the attachment for version 1.0.0 is not base64", nil},
		{"a wrong shasum", good.claiming(strings.Repeat("0", 40), "").String(), 400,
			"the tarball of p@1.0.0 does not match its claimed shasum (claimed " + strings.Repeat("0", 40) + ", computed " + shasumOf(tarball) + ")", nil},
		{"a wrong integrity", good.claiming("", "sha512-AAAA").String(), 400,
			"the tarball of p@1.0.0 does not match its claimed integrity (claimed sha512-AAAA, computed " + integrityOfBytes(tarball) + ")", nil},
		{"an integrity of another algorithm", good.claiming("", "sha1-"+shasumOf(tarball)).String(), 400,
			"the tarball of p@1.0.0 does not match its claimed integrity (claimed sha1-" + shasumOf(tarball) + ", computed " + integrityOfBytes(tarball) + ")", nil},
		{"a bad content hash", good.String(), 400, "X-Artifacts-Content-Hash 'sha256:abc' is not v<n>:<alg>:<hex>", []string{ContentHashHeader, "sha256:abc"}},
		{"an upper-case content hash", good.String(), 400, "X-Artifacts-Content-Hash 'v1:sha256:ABC' is not v<n>:<alg>:<hex>", []string{ContentHashHeader, "v1:sha256:ABC"}},
		{"a version that cannot be a file name", `{"versions":{"1/2":{}},"_attachments":{"x":{"data":"YQ=="}}}`, 400,
			`cannot publish p@1/2: the version cannot be part of the tarball's file name "p-1/2.tgz"`, nil},
	}
	for _, tc := range cases {
		res, body := c.do("PUT", Mount+"/npm/p", c.ci, tc.body, tc.headers...)
		if res.StatusCode != tc.status || errorOf(t, res, body) != tc.want {
			t.Errorf("%s: %d %s\nwant %d %s", tc.name, res.StatusCode, body, tc.status, tc.want)
		}
	}
	// No body at all.
	req, _ := http.NewRequest("PUT", c.env.URL+Mount+"/npm/p", nil)
	req.Header.Set("Authorization", "Bearer "+c.ci)
	if res, body := c.env.Do(t, req); res.StatusCode != 400 || errorOf(t, res, body) != "the publish request carried no body" {
		t.Errorf("no body: %d %s", res.StatusCode, body)
	}
	// None of it stored anything: no row, no file, no temp file.
	if res, _ := c.get("/npm/p"); res.StatusCode != 404 {
		t.Errorf("a refused publish left a package: %d", res.StatusCode)
	}
	assertNoFiles(t, c.env.Data)

	// What is accepted. The checks the Java service does not make: the
	// version text, manifest.name and manifest.version, the attachment's
	// length and content type, the content type of the request.
	accepted := []struct{ name, pkg, body string }{
		{"a missing name and no dist-tags", "a1", `{"versions":{"1.0.0":{}},"_attachments":{"whatever":{"data":"YQ=="}}}`},
		{"a blank name", "a2", `{"name":" ","versions":{"1.0.0":{}},"_attachments":{"whatever":{"data":"YQ=="}}}`},
		{"a version that is not semver", "a3", `{"versions":{"not a version!":{"version":"9.9.9","name":"other"}},"_attachments":{"x":{"data":"YQ==","length":99}}}`},
		{"base64 with line breaks and no padding", "a4", `{"versions":{"1.0.0":{}},"_attachments":{"a4-1.0.0.tgz":{"data":"aGVs\r\nbG8"}}}`},
		{"blank claims", "a5", `{"versions":{"1.0.0":{"dist":{"shasum":"","integrity":" "}}},"_attachments":{"a5-1.0.0.tgz":{"data":"YQ=="}}}`},
		{"text after the document", "a6", `{"versions":{"1.0.0":{}},"_attachments":{"a6-1.0.0.tgz":{"data":"YQ=="}}} trailing`},
	}
	for _, tc := range accepted {
		res, body := c.do("PUT", Mount+"/npm/"+tc.pkg, c.ci, tc.body, "Content-Type", "text/plain")
		if res.StatusCode != 201 || body != `{"ok":true,"id":"`+tc.pkg+`"}` {
			t.Errorf("%s: %d %s", tc.name, res.StatusCode, body)
		}
	}
	// The unvalidated version is in the packument, under latest, with the
	// path's name and the key's version over the manifest's own.
	p := c.packumentOf("a3")
	v := at(p, "versions", "not a version!")
	if at(p, "dist-tags", "latest").s != "not a version!" || at(v, "name").s != "a3" || at(v, "version").s != "not a version!" ||
		keysOf(v) != "version,name,dist" || keysOf(at(v, "dist")) != "tarball,shasum,integrity" ||
		at(v, "dist", "shasum").s != shasumOf([]byte("a")) || at(v, "dist", "integrity").s != integrityOfBytes([]byte("a")) {
		t.Errorf("the packument of a3: %s", p.compact())
	}
	if res, body := c.get("/npm/a4/-/a4-1.0.0.tgz"); res.StatusCode != 200 || body != "hello" {
		t.Errorf("the leniently decoded tarball: %d %q", res.StatusCode, body)
	}
}

func assertNoFiles(t *testing.T, data string) {
	t.Helper()
	_ = filepath.WalkDir(data, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			t.Errorf("a file was left on the volume: %s", path)
		}
		return nil
	})
}

func TestRepublishIsRefused(t *testing.T) {
	c := newClient(t, start(t, nil, nil))
	first := doc("@qits/immutable", "1.0.0")
	c.mustPublish(first)
	want := "cannot publish over the existing @qits/immutable@1.0.0" + immutableSentence
	// The same bytes again, and other bytes: both 403, as in the Java service.
	for name, again := range map[string]publishDoc{"the same bytes": first, "other bytes": first.with([]byte("other bytes"))} {
		res, body := c.publish(again)
		if res.StatusCode != 403 || errorOf(t, res, body) != want {
			t.Errorf("%s: %d %s", name, res.StatusCode, body)
		}
	}
	// The first tarball is still what is served, and no temp file stayed.
	_, body := c.get("/npm/@qits/immutable/-/immutable-1.0.0.tgz")
	if body != string(first.tarball) {
		t.Error("the tarball changed")
	}
	if entries, _ := os.ReadDir(filepath.Join(c.env.Data, ".tmp")); len(entries) != 0 {
		t.Errorf("temp files stayed: %v", entries)
	}
}

func TestScopedNamesAndAttachmentKeys(t *testing.T) {
	c := newClient(t, start(t, nil, nil))
	const name = "@qits/Story-Package"
	// npm keys the attachment by the full name; the unscoped key and a lone
	// attachment under any key are taken too.
	one := doc(name, "1.0.0")
	two := doc(name, "2.0.0")
	two.attachmentKey = "Story-Package-2.0.0.tgz"
	three := doc(name, "3.0.0")
	three.attachmentKey = "anything"
	for i, d := range []publishDoc{one, two, three} {
		path := []string{"/npm/@qits%2fStory-Package", "/npm/@qits%2FStory-Package", "/npm/@qits/Story-Package"}[i]
		if res, body := c.do("PUT", Mount+path, c.ci, d.String()); res.StatusCode != 201 || body != `{"ok":true,"id":"@qits/Story-Package"}` {
			t.Fatalf("publish on %s: %d %s", path, res.StatusCode, body)
		}
	}
	// Every spelling reads the same document.
	var bodies []string
	for _, path := range []string{"/npm/@qits%2fStory-Package", "/npm/@qits%2FStory-Package", "/npm/@qits/Story-Package"} {
		res, body := c.get(path)
		if res.StatusCode != 200 {
			t.Fatalf("%s: %d", path, res.StatusCode)
		}
		bodies = append(bodies, body)
	}
	if bodies[0] != bodies[1] || bodies[1] != bodies[2] {
		t.Error("the spellings read different documents")
	}
	p, _ := parseJSON([]byte(bodies[0]))
	// The tarball URL has the real slash and the unscoped file name.
	wantURL := c.env.URL + Mount + "/npm/@qits/Story-Package/-/Story-Package-2.0.0.tgz"
	if got := at(p, "versions", "2.0.0", "dist", "tarball").s; got != wantURL {
		t.Errorf("tarball url %q, want %q", got, wantURL)
	}
	if keysOf(p) != "_id,name,dist-tags,versions" || at(p, "_id").s != name || at(p, "name").s != name || keysOf(at(p, "versions")) != "1.0.0,2.0.0,3.0.0" {
		t.Errorf("document: %s", bodies[0])
	}
	// The tarball under both spellings; the name part without case.
	for _, path := range []string{"/npm/@qits/Story-Package/-/Story-Package-2.0.0.tgz", "/npm/@qits%2fStory-Package/-/story-package-2.0.0.tgz"} {
		if res, body := c.get(path); res.StatusCode != 200 || body != string(two.tarball) {
			t.Errorf("%s: %d", path, res.StatusCode)
		}
	}
	// On the volume: the layout a person can find.
	if _, err := os.Stat(filepath.Join(c.env.Data, "npm/npm/@qits/Story-Package/-/Story-Package-2.0.0.tgz")); err != nil {
		t.Errorf("the tarball is not where the layout says: %v", err)
	}
	// The dist-tag routes take the same spellings.
	for _, path := range []string{"/npm/-/package/@qits%2fStory-Package/dist-tags", "/npm/-/package/@qits/Story-Package/dist-tags"} {
		if res, body := c.get(path); res.StatusCode != 200 || body != `{"latest":"3.0.0"}` {
			t.Errorf("%s: %d %s", path, res.StatusCode, body)
		}
	}
}

func TestPackumentShape(t *testing.T) {
	c := newClient(t, start(t, nil, nil))
	d := doc("shape", "1.0.0")
	d.extra = `"dependencies":{"left-pad":"^1.0.0"},"big":123456789012345678901234567890,"ratio":1.10,"readme":"é <&>  "`
	c.mustPublish(d)
	// A manifest without dist: dist goes to the end, then name and version stay in place.
	if res, body := c.do("PUT", Mount+"/npm/shape", c.ci,
		`{"dist-tags":{"next":"2.0.0"},"versions":{"2.0.0":{"zeta":1,"version":"x","dist":"not an object"}},"_attachments":{"x":{"data":"YQ=="}}}`); res.StatusCode != 201 {
		t.Fatalf("publish: %d %s", res.StatusCode, body)
	}
	res, body := c.get("/npm/shape", "Accept", "application/vnd.npm.install-v1+json; q=1.0, application/json; q=0.8, */*")
	base := c.env.URL + Mount + "/npm/shape/-/shape-"
	want := `{"_id":"shape","name":"shape","dist-tags":{"latest":"1.0.0","next":"2.0.0"},"versions":{` +
		`"1.0.0":{"name":"shape","version":"1.0.0","description":"a contract package","license":"MIT",` +
		`"dependencies":{"left-pad":"^1.0.0"},"big":123456789012345678901234567890,"ratio":1.10,"readme":"é <&> ` + " " + `",` +
		`"_id":"shape@1.0.0","dist":{"shasum":"` + shasumOf(d.tarball) + `","integrity":"` + integrityOfBytes(d.tarball) + `","tarball":"` + base + `1.0.0.tgz"}},` +
		`"2.0.0":{"zeta":1,"version":"2.0.0","dist":{"tarball":"` + base + `2.0.0.tgz","shasum":"` + shasumOf([]byte("a")) + `","integrity":"` + integrityOfBytes([]byte("a")) + `"},"name":"shape"}}}`
	if res.StatusCode != 200 || body != want {
		t.Errorf("packument:\n got %s\nwant %s", body, want)
	}
	// The full document for the abbreviated type; no caching headers.
	if res.Header.Get("Content-Type") != jsonType || res.Header.Get("ETag") != "" || res.Header.Get("Cache-Control") != "" || res.Header.Get("Last-Modified") != "" {
		t.Errorf("headers: %v", res.Header)
	}
	if head := c.head("/npm/shape"); head.StatusCode != 200 || head.Header.Get("Content-Length") != res.Header.Get("Content-Length") || head.Header.Get("Content-Type") != jsonType {
		t.Errorf("HEAD: %d %v", head.StatusCode, head.Header)
	}
	// The tarball host follows the forwarded headers.
	p := c.packumentOf("shape", "X-Forwarded-Host", "qits.example", "X-Forwarded-Proto", "https", "X-Forwarded-Port", "443")
	if got := at(p, "versions", "1.0.0", "dist", "tarball").s; got != "https://qits.example/artifacts/npm/npm/shape/-/shape-1.0.0.tgz" {
		t.Errorf("forwarded tarball url: %q", got)
	}
	// A host that cannot be a URL is a 400 before the package is looked up.
	for _, pkg := range []string{"shape", "absent"} {
		res, body := c.get("/npm/"+pkg, "X-Forwarded-Host", "bad host")
		if res.StatusCode != 400 || errorOf(t, res, body) != "cannot build an absolute tarball url from this request's Host/X-Forwarded-* headers" {
			t.Errorf("a bad forwarded host for %s: %d %s", pkg, res.StatusCode, body)
		}
	}
	if res, body := c.get("/npm/absent"); res.StatusCode != 404 || errorOf(t, res, body) != "no such package: absent" {
		t.Errorf("an unknown package: %d %s", res.StatusCode, body)
	}
	// The manifest is stored as published, compact.
	manifest, err := Manifest(t.Context(), c.env.Pool, "npm", "shape", "1.0.0")
	if err != nil || string(manifest) != d.versionJSON() {
		t.Errorf("stored manifest: %s %v", manifest, err)
	}
	if _, err := Manifest(t.Context(), c.env.Pool, "npm", "shape", "9.9.9"); !errors.Is(err, ErrNoSuchVersion) {
		t.Errorf("Manifest of an unknown version: %v", err)
	}
}

func TestTarball(t *testing.T) {
	c := newClient(t, start(t, nil, nil))
	d := doc("tar", "1.0.0")
	c.mustPublish(d)
	sum := sha256.Sum256(d.tarball)
	path := "/npm/tar/-/tar-1.0.0.tgz"
	if v, _ := Versions(t.Context(), c.env.Pool, "npm", "tar"); len(v) != 1 || v[0].AccessedAt != nil || v[0].StoredAt.IsZero() ||
		v[0].SHA256 != hex.EncodeToString(sum[:]) || v[0].Source != "publish" || v[0].TarballPath != "npm/npm/tar/-/tar-1.0.0.tgz" {
		t.Errorf("before a read: %+v", v)
	}
	for _, method := range []string{"HEAD", "GET"} {
		res, body := c.do(method, Mount+path, c.any, "", "Range", "bytes=0-9", "If-None-Match", `"`+hex.EncodeToString(sum[:])+`"`)
		h := res.Header
		if res.StatusCode != 200 || h.Get("Content-Type") != "application/octet-stream" || h.Get("Content-Length") != "2071" ||
			h.Get("ETag") != `"`+hex.EncodeToString(sum[:])+`"` || h.Get("Cache-Control") != "public, max-age=31536000, immutable" ||
			h.Get("X-Npm-Integrity") != integrityOfBytes(d.tarball) {
			t.Errorf("%s: %d %v", method, res.StatusCode, h)
		}
		if (method == "GET" && body != string(d.tarball)) || (method == "HEAD" && body != "") {
			t.Errorf("%s body: %d bytes", method, len(body))
		}
		// A read is an access (a HEAD too).
		if v, _ := Versions(t.Context(), c.env.Pool, "npm", "tar"); method == "HEAD" && v[0].AccessedAt == nil {
			t.Error("a HEAD did not count as an access")
		}
	}
	for path, want := range map[string]string{
		"/npm/tar/-/tar-2.0.0.tgz":   "no such version: tar@2.0.0",
		"/npm/tar/-/other-1.0.0.tgz": "other-1.0.0.tgz is not a tarball of tar",
		"/npm/tar/-/tar.tgz":         "tar.tgz is not a tarball of tar",
		"/npm/none/-/none-1.0.0.tgz": "no such version: none@1.0.0",
	} {
		if res, body := c.get(path); res.StatusCode != 404 || errorOf(t, res, body) != want {
			t.Errorf("%s: %d %s", path, res.StatusCode, body)
		}
	}
}

func TestLatestOnlyMovesForward(t *testing.T) {
	c := newClient(t, start(t, nil, nil))
	const name = "@qits/forward"
	c.mustPublish(doc(name, "2026.801.63140"))
	// A bare publish of a lower version: 403, and the whole version is undone.
	lower := doc(name, "2026.801.63140-main.g0fe7780")
	res, body := c.publish(lower)
	want := "cannot move the latest dist-tag of @qits/forward back from 2026.801.63140 to 2026.801.63140-main.g0fe7780 — latest only ever moves forward; publish a prerelease under its own dist-tag instead (npm publish --tag main)"
	if res.StatusCode != 403 || errorOf(t, res, body) != want {
		t.Fatalf("a lower latest: %d %s", res.StatusCode, body)
	}
	if got := keysOf(at(c.packumentOf(name), "versions")); got != "2026.801.63140" {
		t.Errorf("the refused version is listed: %s", got)
	}
	if res, _ := c.get("/npm/@qits/forward/-/forward-2026.801.63140-main.g0fe7780.tgz"); res.StatusCode != 404 {
		t.Errorf("the refused version's tarball: %d", res.StatusCode)
	}
	if _, err := os.Stat(filepath.Join(c.env.Data, "npm/npm/@qits/forward/-/forward-2026.801.63140-main.g0fe7780.tgz")); !os.IsNotExist(err) {
		t.Errorf("the refused version's file: %v", err)
	}
	// The same version under its own tag is fine. So is a document with no
	// dist-tags at a higher version: it means latest.
	c.mustPublish(lower.tagged("main"))
	c.mustPublish(doc(name, "2026.802.1").tagged(""))
	// A lower release, and a version that is not semver.
	res, body = c.publish(doc(name, "1.0.0"))
	if res.StatusCode != 403 || !strings.HasSuffix(errorOf(t, res, body), "latest only ever moves forward; publish a higher version, or move a dist-tag other than latest") {
		t.Errorf("a lower release: %d %s", res.StatusCode, body)
	}
	res, body = c.publish(doc(name, "next"))
	if res.StatusCode != 403 || !strings.HasSuffix(errorOf(t, res, body), "next is not a semver version, so the two cannot be ordered; this registry publishes semver only") {
		t.Errorf("not semver onto latest: %d %s", res.StatusCode, body)
	}
	// A tag of the document that names another version is ignored: latest then.
	other := doc(name, "0.0.1")
	if res, _ := c.do("PUT", Mount+"/npm/"+encoded(name), c.ci, strings.Replace(other.String(), `{"latest":"0.0.1"}`, `{"beta":"9.9.9"}`, 1)); res.StatusCode != 403 {
		t.Errorf("a document whose tags name another version did not mean latest: %d", res.StatusCode)
	}
	_, body = c.get("/npm/-/package/" + encoded(name) + "/dist-tags")
	if body != `{"latest":"2026.802.1","main":"2026.801.63140-main.g0fe7780"}` {
		t.Errorf("tags: %s", body)
	}
	// The first latest of a package may be anything.
	c.mustPublish(doc("first-latest", "not-semver"))
	if res, _ := c.publish(doc("first-latest", "1.0.0")); res.StatusCode != 403 {
		t.Errorf("latest moved off a version that is not semver: %d", res.StatusCode)
	}
}

func TestDistTagRoutes(t *testing.T) {
	c := newClient(t, start(t, nil, nil))
	const name = "tags"
	if res, body := c.get("/npm/-/package/tags/dist-tags"); res.StatusCode != 404 || errorOf(t, res, body) != "no such package: tags" {
		t.Errorf("tags of an unknown package: %d %s", res.StatusCode, body)
	}
	c.mustPublish(doc(name, "1.0.0").tagged("main"))
	c.mustPublish(doc(name, "2.0.0").tagged("main"))
	if _, body := c.get("/npm/-/package/tags/dist-tags"); body != `{"main":"2.0.0"}` {
		t.Errorf("tags: %s", body)
	}
	cases := []struct {
		name, tag, body string
		status          int
		want            string
	}{
		{"a JSON string", "latest", `"1.0.0"`, 200, `{"latest":"1.0.0","main":"2.0.0"}`},
		{"bare text with white space", "beta", " 1.0.0\n", 200, `{"beta":"1.0.0","latest":"1.0.0","main":"2.0.0"}`},
		{"a JSON string with white space", "beta", ` " 2.0.0 " `, 200, `{"beta":"2.0.0","latest":"1.0.0","main":"2.0.0"}`},
		{"any tag but latest moves back", "main", `"1.0.0"`, 200, `{"beta":"2.0.0","latest":"1.0.0","main":"1.0.0"}`},
		{"latest forward", "latest", `"2.0.0"`, 200, `{"beta":"2.0.0","latest":"2.0.0","main":"1.0.0"}`},
		{"latest to the same version", "latest", `"2.0.0"`, 200, `{"beta":"2.0.0","latest":"2.0.0","main":"1.0.0"}`},
		{"latest back", "latest", `"1.0.0"`, 403, "cannot move the latest dist-tag of tags back from 2.0.0 to 1.0.0 — latest only ever moves forward; publish a higher version, or move a dist-tag other than latest"},
		{"an empty body", "x", "", 400, "no version in the body of the x dist-tag PUT for tags"},
		{"white space", "x", " \n", 400, "no version in the body of the x dist-tag PUT for tags"},
		{"an empty JSON string", "x", `""`, 400, "the body of the x dist-tag PUT for tags is not a JSON string naming a version"},
		{"a broken JSON string", "x", `"1.0.0`, 400, "the body of the x dist-tag PUT for tags is not a JSON string naming a version"},
		{"a version that is not published", "x", `"9.9.9"`, 404, "cannot point the x dist-tag at tags@9.9.9 — no such version is published here; publish it first"},
		{"a body over 4096 bytes", "x", strings.Repeat("1", 4097), 413, "the body of a dist-tag PUT is larger than 4096 bytes, the cap of this route"},
	}
	for _, tc := range cases {
		res, body := c.putTag(name, tc.tag, tc.body)
		switch {
		case res.StatusCode != tc.status:
			t.Errorf("%s: %d %s", tc.name, res.StatusCode, body)
		case tc.status == 200 && (body != tc.want || res.Header.Get("Content-Type") != jsonType):
			t.Errorf("%s: %s", tc.name, body)
		case tc.status != 200 && errorOf(t, res, body) != tc.want:
			t.Errorf("%s: %s", tc.name, body)
		}
	}
	// A chunked body over the cap.
	req, _ := http.NewRequest("PUT", c.env.URL+Mount+"/npm/-/package/tags/dist-tags/x", io.MultiReader(strings.NewReader(strings.Repeat("1", 5000))))
	req.Header.Set("Authorization", "Bearer "+c.ci)
	if res, _ := c.env.Do(t, req); res.StatusCode != 413 {
		t.Errorf("a chunked body over the cap: %d", res.StatusCode)
	}
	if res, body := c.do("PUT", Mount+"/npm/-/package/absent/dist-tags/x", c.ci, `"1.0.0"`); res.StatusCode != 404 ||
		errorOf(t, res, body) != "cannot point the x dist-tag at absent@1.0.0 — no such version is published here; publish it first" {
		t.Errorf("a tag of an unknown package: %d %s", res.StatusCode, body)
	}
	// The packument carries the same map.
	if got := at(c.packumentOf(name), "dist-tags").compact(); got != `{"beta":"2.0.0","latest":"2.0.0","main":"1.0.0"}` {
		t.Errorf("dist-tags of the packument: %s", got)
	}
}

// The two kinds of 413: the route's cap answers in the family's shape; the
// global ceiling answers with no body.
func TestPublishSizeLimits(t *testing.T) {
	c := newClient(t, start(t, nil, func(cfg *config.Config) {
		cfg.Limits.NPMPublish = 8 << 10
		cfg.Limits.Body = 64 << 10
	}))
	fits := doc("fits", "1.0.0")
	if len(fits.String()) > 8<<10 {
		t.Fatalf("the fixture grew: %d", len(fits.String()))
	}
	c.mustPublish(fits)
	big := doc("big", "1.0.0").with(bytes.Repeat([]byte("x"), 8<<10))
	want := "the publish document is larger than 8192 bytes, the cap of this route"
	// A declared length over the cap, and a chunked body that passes it.
	res, body := c.publish(big)
	if res.StatusCode != 413 || errorOf(t, res, body) != want || !res.Close {
		t.Errorf("a declared length over the cap: %d %s", res.StatusCode, body)
	}
	chunked := func(doc string) (*http.Response, string) {
		req, _ := http.NewRequest("PUT", c.env.URL+Mount+"/npm/big", io.MultiReader(strings.NewReader(doc)))
		req.Header.Set("Authorization", "Bearer "+c.ci)
		return c.env.Do(t, req)
	}
	res, body = chunked(big.String())
	if res.StatusCode != 413 || errorOf(t, res, body) != want || !res.Close {
		t.Errorf("a chunked body over the cap: %d %s", res.StatusCode, body)
	}
	// Over the cap only by what follows the document.
	if res, _ := chunked(doc("big", "1.0.0").String() + strings.Repeat(" ", 8<<10)); res.StatusCode != 413 {
		t.Errorf("a document with a long tail: %d", res.StatusCode)
	}
	// The global ceiling: a bare 413.
	huge := doc("big", "1.0.0").with(bytes.Repeat([]byte("x"), 64<<10))
	for name, send := range map[string]func() (*http.Response, string){
		"declared": func() (*http.Response, string) { return c.publish(huge) },
		"chunked":  func() (*http.Response, string) { return chunked(huge.String()) },
	} {
		res, body := send()
		// A chunked body passes the route's cap first: that 413 has a body.
		if res.StatusCode != 413 || (name == "declared" && body != "") || !res.Close {
			t.Errorf("%s over the ceiling: %d %q", name, res.StatusCode, body)
		}
	}
	if res, _ := c.get("/npm/big"); res.StatusCode != 404 {
		t.Errorf("an oversized publish stored something: %d", res.StatusCode)
	}
	if entries, _ := os.ReadDir(filepath.Join(c.env.Data, ".tmp")); len(entries) != 0 {
		t.Errorf("temp files stayed: %v", entries)
	}
}

// Several versions in one document are not atomic: each commits on its own.
func TestSeveralVersionsInOneDocument(t *testing.T) {
	c := newClient(t, start(t, nil, nil))
	a, b := doc("multi", "1.0.0"), doc("multi", "2.0.0")
	body := `{"name":"multi","dist-tags":{"latest":"2.0.0","old":"1.0.0"},"versions":{"1.0.0":` + a.versionJSON() + `,"2.0.0":` + b.versionJSON() +
		`,"3.0.0":"broken"},"_attachments":{` + a.attachmentJSON() + `,` + b.attachmentJSON() + `}}`
	res, answer := c.do("PUT", Mount+"/npm/multi", c.ci, body)
	if res.StatusCode != 400 || errorOf(t, res, answer) != "the manifest for 3.0.0 is not a JSON object" {
		t.Fatalf("the third version: %d %s", res.StatusCode, answer)
	}
	p := c.packumentOf("multi")
	if keysOf(at(p, "versions")) != "1.0.0,2.0.0" || at(p, "dist-tags").compact() != `{"latest":"2.0.0","old":"1.0.0"}` {
		t.Errorf("after a half-failed document: %s", p.compact())
	}
	// One attachment for two versions: both get the bytes.
	only := `{"versions":{"1.0.0":{},"2.0.0":{}},"dist-tags":{"a":"1.0.0","b":"2.0.0"},"_attachments":{"any":{"data":"aGVsbG8="}}}`
	if res, answer := c.do("PUT", Mount+"/npm/shared", c.ci, only); res.StatusCode != 201 {
		t.Fatalf("one attachment for two versions: %d %s", res.StatusCode, answer)
	}
	for _, v := range []string{"1.0.0", "2.0.0"} {
		if res, body := c.get("/npm/shared/-/shared-" + v + ".tgz"); res.StatusCode != 200 || body != "hello" {
			t.Errorf("shared@%s: %d %q", v, res.StatusCode, body)
		}
	}
	if entries, _ := os.ReadDir(filepath.Join(c.env.Data, ".tmp")); len(entries) != 0 {
		t.Errorf("temp files stayed: %v", entries)
	}
}

func TestContentHash(t *testing.T) {
	c := newClient(t, start(t, nil, nil))
	ctx := t.Context()
	recorded := func(version string) string {
		value, _, err := contenthash.Lookup(ctx, c.env.Pool, "npm", contenthash.NPM, "contract-package", version)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	seed := func(version, value string) {
		t.Helper()
		if _, err := c.env.Pool.Exec(ctx, `insert into contenthash_entry (repository, ecosystem, package_name, version, value) values ('npm','npm','contract-package',$1,$2)`, version, value); err != nil {
			t.Fatal(err)
		}
	}
	hash := "v1:sha256:" + strings.Repeat("c", 64)
	c.mustPublish(doc("contract-package", "2100.1.0"), ContentHashHeader, hash)
	c.mustPublish(doc("contract-package", "2100.0.9-main.gabc").tagged("main"))
	c.mustPublish(doc("contract-package", "weird").tagged("odd"))
	if got := recorded("2100.1.0"); got != hash {
		t.Errorf("recorded: %q", got)
	}
	if got := recorded("weird"); got != "" {
		t.Errorf("a publish without the header recorded %q", got)
	}
	// The read route of the contenthash family sees the publish. "newest" is
	// by semver, not by dist-tag; a version that is not semver is lowest.
	for path, want := range map[string]string{
		"/npm/contract-package/-/2100.1.0": `{"ecosystem":"npm","name":"contract-package","version":"2100.1.0","contentHash":"` + hash + `"}`,
		"/npm/contract-package/-/newest":   `{"ecosystem":"npm","name":"contract-package","version":"2100.1.0","contentHash":"` + hash + `"}`,
		"/npm/contract-package/-/weird":    `{"ecosystem":"npm","name":"contract-package","version":"weird","contentHash":null}`,
	} {
		if res, body := c.do("GET", contenthash.Mount+path, c.any, ""); res.StatusCode != 200 || body != want {
			t.Errorf("%s: %d %s", path, res.StatusCode, body)
		}
	}
	if res, _ := c.do("GET", contenthash.Mount+"/npm/contract-package/-/9.9.9", c.any, ""); res.StatusCode != 404 {
		t.Errorf("the content hash of an unknown version: %d", res.StatusCode)
	}
	var reg hashRegistry
	if !reg.Less("weird", "0.0.1") || !reg.Less("2100.0.9-main.gabc", "2100.0.9") || reg.Less("2.0.0", "2.0.0") {
		t.Error("Less is not semver precedence with the unparsable lowest")
	}
	// A re-publish never reaches the 409: it is the 403 already.
	if res, _ := c.publish(doc("contract-package", "2100.1.0"), ContentHashHeader, "v1:sha256:dd"); res.StatusCode != 403 {
		t.Errorf("a re-publish with another hash: %d", res.StatusCode)
	}
	// The 409 itself: a hash on record for a version that is not published.
	// (No npm route leaves this state behind; the rule is kept all the same.)
	seed("2100.2.0", "v1:sha256:aa")
	res, body := c.publish(doc("contract-package", "2100.2.0"), ContentHashHeader, "v1:sha256:bb")
	if res.StatusCode != 409 || errorOf(t, res, body) != "contract-package@2100.2.0 already records content hash v1:sha256:aa; this upload says v1:sha256:bb" {
		t.Errorf("another hash on record: %d %s", res.StatusCode, body)
	}
	// As in the Java service the version is published all the same, and the
	// first hash stays.
	if res, _ := c.get("/npm/contract-package/-/contract-package-2100.2.0.tgz"); res.StatusCode != 200 || recorded("2100.2.0") != "v1:sha256:aa" {
		t.Errorf("after the 409: tarball %d, hash %q", res.StatusCode, recorded("2100.2.0"))
	}
	// The same hash on record is fine.
	seed("2100.3.0", "v1:sha256:bb")
	c.mustPublish(doc("contract-package", "2100.3.0"), ContentHashHeader, "v1:sha256:bb")
}

// A deleted version leaves a tombstone: only the same bytes restore it.
func TestDeleteAndTombstone(t *testing.T) {
	c := newClient(t, start(t, nil, nil))
	ctx := t.Context()
	const name = "@qits/swept"
	one, two := doc(name, "1.0.0"), doc(name, "2.0.0")
	c.mustPublish(one, ContentHashHeader, "v1:sha256:11")
	c.mustPublish(two)
	file := filepath.Join(c.env.Data, "npm/npm/@qits/swept/-/swept-1.0.0.tgz")

	// A version a dist-tag names is refused; nothing changes.
	var tagged *TaggedError
	err := Delete(ctx, c.env.Deps, "npm", name, "2.0.0")
	if !errors.As(err, &tagged) || tagged.Tag != "latest" ||
		err.Error() != "refusing to collect @qits/swept@2.0.0 — the latest dist-tag names it, and a dist-tag pointing at a version the packument no longer lists is a broken package" {
		t.Fatalf("Delete of a tagged version: %v", err)
	}
	if err := Delete(ctx, c.env.Deps, "npm", name, "9.9.9"); !errors.Is(err, ErrNoSuchVersion) || err.Error() != "npm: no such version @qits/swept@9.9.9 to collect" {
		t.Errorf("Delete of an unknown version: %v", err)
	}
	// Delete: the row, the content hash, the stored_file row and the file go.
	if err := Delete(ctx, c.env.Deps, "npm", name, "1.0.0"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Errorf("the tarball file stayed: %v", err)
	}
	if _, err := c.env.Deps.Files.Get(ctx, "npm/npm/@qits/swept/-/swept-1.0.0.tgz"); err == nil {
		t.Error("the stored_file row stayed")
	}
	if value, found, _ := contenthash.Lookup(ctx, c.env.Pool, "npm", contenthash.NPM, name, "1.0.0"); found {
		t.Errorf("the content hash stayed: %s", value)
	}
	// Reads do not see it any more.
	if got := keysOf(at(c.packumentOf(name), "versions")); got != "2.0.0" {
		t.Errorf("versions after the delete: %s", got)
	}
	if res, body := c.get("/npm/@qits/swept/-/swept-1.0.0.tgz"); res.StatusCode != 404 || errorOf(t, res, body) != "no such version: @qits/swept@1.0.0" {
		t.Errorf("the tarball after the delete: %d %s", res.StatusCode, body)
	}
	if res, body := c.putTag(name, "old", `"1.0.0"`); res.StatusCode != 404 {
		t.Errorf("a tag onto the deleted version: %d %s", res.StatusCode, body)
	}
	if err := Delete(ctx, c.env.Deps, "npm", name, "1.0.0"); !errors.Is(err, ErrNoSuchVersion) {
		t.Errorf("a second Delete: %v", err)
	}
	// Other bytes are refused, with the time of the delete in the sentence.
	res, body := c.publish(one.with([]byte("other bytes")).tagged("old"))
	sentence := errorOf(t, res, body)
	const head = "cannot publish @qits/swept@1.0.0 — that version was published here and later removed by garbage collection on 20"
	const tail = "Z; a name may be restored with the bytes it had and with no others, and these are different bytes. Bump the version"
	if res.StatusCode != 403 || !strings.HasPrefix(sentence, head) || !strings.HasSuffix(sentence, tail) {
		t.Errorf("other bytes over a tombstone: %d %s", res.StatusCode, body)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Errorf("the refused bytes are on the volume: %v", err)
	}
	// The same bytes restore the version, and the tombstone goes.
	c.mustPublish(one.tagged("old"))
	if res, body := c.get("/npm/@qits/swept/-/swept-1.0.0.tgz"); res.StatusCode != 200 || body != string(one.tarball) {
		t.Errorf("the restored tarball: %d", res.StatusCode)
	}
	var stones int
	_ = c.env.Pool.QueryRow(ctx, `select count(*) from npm_version_tombstone`).Scan(&stones)
	if stones != 0 {
		t.Errorf("tombstones after the restore: %d", stones)
	}
	// It is immutable again, and it can be deleted again once no tag names it.
	if res, _ := c.publish(one.tagged("old")); res.StatusCode != 403 {
		t.Errorf("a re-publish after the restore: %d", res.StatusCode)
	}
	if removed, err := DeleteDistTag(ctx, c.env.Deps, "npm", name, "old"); err != nil || !removed {
		t.Fatalf("DeleteDistTag: %v %v", removed, err)
	}
	if removed, _ := DeleteDistTag(ctx, c.env.Deps, "npm", name, "old"); removed {
		t.Error("DeleteDistTag removed a tag twice")
	}
	if err := Delete(ctx, c.env.Deps, "npm", name, "1.0.0"); err != nil {
		t.Fatal(err)
	}
	// A tombstone without recorded bytes lets nothing in.
	if _, err := c.env.Pool.Exec(ctx, `update npm_version_tombstone set tarball_sha256 = null, collected_at = '2026-09-05T18:04:11.123456Z'`); err != nil {
		t.Fatal(err)
	}
	res, body = c.publish(one.tagged("old"))
	want := "cannot publish @qits/swept@1.0.0 — that version was published here and later removed by garbage collection on 2026-09-05T18:04:11.123456Z; the bytes it held were not recorded, so nothing can be shown to be a restore of them. Bump the version"
	if res.StatusCode != 403 || errorOf(t, res, body) != want {
		t.Errorf("a tombstone without bytes: %d %s", res.StatusCode, body)
	}
	// The lists for the GC.
	all, err := RepositoryVersions(ctx, c.env.Pool, "npm")
	if err != nil || len(all) != 1 || all[0].Package != name || all[0].Version != "2.0.0" || all[0].SizeBytes != int64(len(two.tarball)) {
		t.Errorf("RepositoryVersions: %+v %v", all, err)
	}
	tags, err := RepositoryDistTags(ctx, c.env.Pool, "npm")
	if err != nil || len(tags) != 1 || tags[0].Package != name || tags[0].Tag != "latest" || tags[0].Version != "2.0.0" || tags[0].UpdatedAt.IsZero() {
		t.Errorf("RepositoryDistTags: %+v %v", tags, err)
	}
}
