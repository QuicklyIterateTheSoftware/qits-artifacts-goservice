package npm

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/config"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/contenthash"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// start runs the service with the npm family and the seeded repositories.
// java, when set, is served as the Java service.
func start(t testing.TB, java http.Handler, change func(*config.Config)) *testkit.Env {
	t.Helper()
	return testkit.Start(t, testkit.Options{
		Families: []app.Family{repositories.Family(), Family(), contenthash.Family()},
		Java:     java,
		Config:   change,
	})
}

// --- the fixture of the Java contract tests (ProviderStates.npmTarball) ---

// contractManifest is the package.json of the Java contract fixtures.
func contractManifest(name, version string) string {
	return `{"name":"` + name + `","version":"` + version + `","description":"a contract package","license":"MIT"}`
}

// contractTarball packs package/package.json as the Java contract tests do:
// one ustar entry (mode 0644, mtime 0, no owner) in a gzip of stored blocks.
// The bytes are the same as the Java fixture's, so the digests frozen in the
// golden masters hold.
func contractTarball(name, version string) []byte {
	return tarGz("package/package.json", []byte(contractManifest(name, version)+"\n"))
}

func tarGz(path string, content []byte) []byte {
	header := make([]byte, 512)
	copy(header, path)
	copy(header[100:], "0000644 ")
	copy(header[108:], "0000000 ")
	copy(header[116:], "0000000 ")
	copy(header[124:], fmt.Sprintf("%011o ", len(content)))
	copy(header[136:], "00000000000 ")
	copy(header[148:], "        ")
	header[156] = '0'
	copy(header[257:], "ustar\x0000")
	copy(header[329:], "0000000 ")
	copy(header[337:], "0000000 ")
	sum := 0
	for _, c := range header {
		sum += int(c)
	}
	copy(header[148:], fmt.Sprintf("%06o\x00 ", sum))
	tar := append(header, content...)
	tar = append(tar, make([]byte, (512-len(content)%512)%512+1024)...)

	var out bytes.Buffer
	out.Write([]byte{0x1f, 0x8b, 8, 0, 0, 0, 0, 0, 0, 0xff})
	for offset := 0; ; {
		n := min(0xffff, len(tar)-offset)
		last := byte(0)
		if offset+n == len(tar) {
			last = 1
		}
		out.Write([]byte{last, byte(n), byte(n >> 8), byte(^n), byte(^n >> 8)})
		out.Write(tar[offset : offset+n])
		if offset += n; offset >= len(tar) {
			break
		}
	}
	crc := crc32.ChecksumIEEE(tar)
	out.Write([]byte{byte(crc), byte(crc >> 8), byte(crc >> 16), byte(crc >> 24)})
	out.Write([]byte{byte(len(tar)), byte(len(tar) >> 8), byte(len(tar) >> 16), byte(len(tar) >> 24)})
	return out.Bytes()
}

func shasumOf(b []byte) string { s := sha1.Sum(b); return hex.EncodeToString(s[:]) }

func integrityOfBytes(b []byte) string {
	s := sha512.Sum512(b)
	return "sha512-" + base64.StdEncoding.EncodeToString(s[:])
}

// publishDoc is the document npm publish sends, as the Java fixtures write
// it (ProviderStates.npmPublishDocument): the manifest with _id and dist,
// one dist-tag, the tarball under <name>-<version>.tgz.
type publishDoc struct {
	name, version, tag string
	tarball            []byte
	// extra is added to the version's manifest, as raw JSON members
	// (`"dependencies":{...}`).
	extra string
	// shasum and integrity replace the computed claims when set.
	shasum, integrity string
	// attachmentKey replaces <name>-<version>.tgz when set.
	attachmentKey string
}

func doc(name, version string) publishDoc {
	return publishDoc{name: name, version: version, tag: "latest", tarball: contractTarball(name, version)}
}

func (d publishDoc) tagged(tag string) publishDoc { d.tag = tag; return d }

func (d publishDoc) with(tarball []byte) publishDoc { d.tarball = tarball; return d }

func (d publishDoc) versionJSON() string {
	shasum, integrity := shasumOf(d.tarball), integrityOfBytes(d.tarball)
	if d.shasum != "" {
		shasum = d.shasum
	}
	if d.integrity != "" {
		integrity = d.integrity
	}
	manifest := contractManifest(d.name, d.version)
	extra := ""
	if d.extra != "" {
		extra = "," + d.extra
	}
	return manifest[:len(manifest)-1] + extra + `,"_id":"` + d.name + "@" + d.version + `","dist":{"shasum":"` + shasum +
		`","integrity":"` + integrity + `"}}`
}

func (d publishDoc) attachmentJSON() string {
	key := d.attachmentKey
	if key == "" {
		key = d.name + "-" + d.version + ".tgz"
	}
	return `"` + key + `":{"content_type":"application/octet-stream","data":"` +
		base64.StdEncoding.EncodeToString(d.tarball) + `","length":` + fmt.Sprint(len(d.tarball)) + `}`
}

func (d publishDoc) String() string {
	tags := `{"` + d.tag + `":"` + d.version + `"}`
	if d.tag == "" {
		tags = `{}`
	}
	return `{"_id":"` + d.name + `","name":"` + d.name + `","dist-tags":` + tags +
		`,"versions":{"` + d.version + `":` + d.versionJSON() + `},"access":"public","_attachments":{` + d.attachmentJSON() + `}}`
}

// --- requests ---

type client struct {
	t   testing.TB
	env *testkit.Env
	ci  string // a CI run's bearer
	any string // an agent's bearer, for reads
}

func newClient(t testing.TB, env *testkit.Env) *client {
	return &client{t: t, env: env, ci: env.Idp.CIRun(t), any: env.Idp.Agent(t)}
}

// encoded writes a scoped name as npm does in a path: @scope%2fname.
func encoded(name string) string { return strings.Replace(name, "/", "%2f", 1) }

func (c *client) do(method, path, bearer, body string, headers ...string) (*http.Response, string) {
	c.t.Helper()
	var r *strings.Reader
	req, err := http.NewRequest(method, c.env.URL+path, nil)
	if body != "" {
		r = strings.NewReader(body)
		req, err = http.NewRequest(method, c.env.URL+path, r)
	}
	if err != nil {
		c.t.Fatal(err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	return c.env.Do(c.t, req)
}

func (c *client) get(path string, headers ...string) (*http.Response, string) {
	c.t.Helper()
	return c.do("GET", Mount+path, c.any, "", headers...)
}

func (c *client) head(path string) *http.Response {
	c.t.Helper()
	res, _ := c.do("HEAD", Mount+path, c.any, "")
	return res
}

// publish PUTs a publish document to the repository "npm".
func (c *client) publish(d publishDoc, headers ...string) (*http.Response, string) {
	c.t.Helper()
	return c.do("PUT", Mount+"/npm/"+encoded(d.name), c.ci, d.String(), headers...)
}

// mustPublish publishes and fails the test unless the answer is 201.
func (c *client) mustPublish(d publishDoc, headers ...string) {
	c.t.Helper()
	if res, body := c.publish(d, headers...); res.StatusCode != 201 {
		c.t.Fatalf("publish %s@%s: %d %s", d.name, d.version, res.StatusCode, body)
	}
}

func (c *client) putTag(name, tag, body string) (*http.Response, string) {
	c.t.Helper()
	return c.do("PUT", Mount+"/npm/-/package/"+encoded(name)+"/dist-tags/"+tag, c.ci, body)
}

// errorOf is the sentence of an {"error":...} body; it fails the test when
// the body has another shape.
func errorOf(t testing.TB, res *http.Response, body string) string {
	t.Helper()
	var e map[string]string
	if err := json.Unmarshal([]byte(body), &e); err != nil || len(e) != 1 || e["error"] == "" {
		t.Fatalf("not an {\"error\":...} body: %d %q", res.StatusCode, body)
	}
	if got := res.Header.Get("Content-Type"); got != jsonType {
		t.Errorf("error content type: %q", got)
	}
	return e["error"]
}

// packumentOf reads the packument as an ordered tree.
func (c *client) packumentOf(name string, headers ...string) node {
	c.t.Helper()
	res, body := c.get("/npm/"+encoded(name), headers...)
	if res.StatusCode != 200 {
		c.t.Fatalf("packument of %s: %d %s", name, res.StatusCode, body)
	}
	n, err := parseJSON([]byte(body))
	if err != nil {
		c.t.Fatalf("packument of %s is not JSON: %s", name, body)
	}
	return n
}

func keysOf(n node) string {
	if n.kind != kObject {
		return "<not an object>"
	}
	return strings.Join(n.obj.keys, ",")
}

func at(n node, path ...string) node {
	for _, key := range path {
		n, _ = n.member(key)
	}
	return n
}

func testdata(t testing.TB, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// pretty renders compact JSON as the golden masters are written:
// JSON.stringify(value, null, 2) and a newline. Key order is kept.
func pretty(t testing.TB, compact string) string {
	t.Helper()
	var b bytes.Buffer
	if err := json.Indent(&b, []byte(compact), "", "  "); err != nil {
		t.Fatalf("not JSON: %s", compact)
	}
	return b.String() + "\n"
}

func (d publishDoc) claiming(shasum, integrity string) publishDoc {
	d.shasum, d.integrity = shasum, integrity
	return d
}

func jsonUnmarshal(s string, v any) error { return json.Unmarshal([]byte(s), v) }

// mustPublishOrRestore publishes d; a 403 "immutable" (it is there) is fine too.
func (c *client) mustPublishOrRestore(d publishDoc) {
	c.t.Helper()
	res, body := c.publish(d)
	if res.StatusCode != 201 && !(res.StatusCode == 403 && strings.Contains(body, "immutable")) {
		c.t.Fatalf("publish %s@%s: %d %s", d.name, d.version, res.StatusCode, body)
	}
}

func asTagged(err error, target **TaggedError) bool { return errors.As(err, target) }

func waitABit() { time.Sleep(20 * time.Millisecond) }
