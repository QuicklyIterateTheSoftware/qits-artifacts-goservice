package blobs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/config"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const base = "/artifacts/api/repositories/"

func start(t *testing.T, cfg func(*config.Config)) *testkit.Env {
	t.Helper()
	return testkit.Start(t, testkit.Options{Families: []app.Family{repositories.Family(), Family()}, Config: cfg})
}

// contractPNG is the 33-byte PNG of the Java contract tests: a signature
// and a 1x1 IHDR, salted.
func contractPNG(salt uint32) []byte {
	png := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 13, 'I', 'H', 'D', 'R', 0, 0, 0, 1, 0, 0, 0, 1, 8, 6, 0, 0, 0}
	return binary.BigEndian.AppendUint32(png, salt)
}

// png makes a PNG head with the given size, padded with extra bytes.
func png(width, height uint32, extra int) []byte {
	out := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 13, 'I', 'H', 'D', 'R'}
	out = binary.BigEndian.AppendUint32(out, width)
	out = binary.BigEndian.AppendUint32(out, height)
	return append(out, bytes.Repeat([]byte{7}, extra)...)
}

func sha(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

var (
	baselineMeta   = map[string]string{"git.repository.name": "qits-landing-app", "qits.path": "baselines/projects/list.png"}
	screenshotMeta = map[string]string{
		"git.branch.name": "main", "git.commit.hash": "abc", "qits.userflow.name": "story-flow", "qits.userflow.hash": "h1",
		"qits.display.name": "Story", "qits.diff.hash": "d1", "media.resolution.width": "1", "media.resolution.height": "1",
	}
	videoMeta = map[string]string{
		"git.branch.name": "main", "git.commit.hash": "abc", "qits.userflow.name": "story-flow", "qits.userflow.hash": "h1",
		"qits.display.name": "Story", "qits.diff.hash": "d1", "media.resolution.length": "1200",
	}
)

func without(meta map[string]string, key string) map[string]string {
	out := map[string]string{}
	for k, v := range meta {
		if k != key {
			out[k] = v
		}
	}
	return out
}

func with(meta map[string]string, key, value string) map[string]string {
	out := without(meta, "")
	out[key] = value
	return out
}

// post uploads body with a bearer, a Content-Type and metadata headers.
func post(t *testing.T, env *testkit.Env, repo, bearer, contentType string, meta map[string]string, body io.Reader) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest("POST", env.URL+base+repo+"/blobs", body)
	if err != nil {
		t.Fatal(err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	for k, v := range meta {
		// The spelling a client sends: Go would rewrite it through Set.
		req.Header["X-Artifacts-Meta-"+k] = []string{v}
	}
	return env.Do(t, req)
}

func uploadOK(t *testing.T, env *testkit.Env, repo, contentType string, meta map[string]string, body []byte) (id string, existing bool) {
	t.Helper()
	res, out := post(t, env, repo, env.Idp.CIRun(t), contentType, meta, bytes.NewReader(body))
	if res.StatusCode != 201 {
		t.Fatalf("upload to %s: %d %s", repo, res.StatusCode, out)
	}
	var answer struct {
		ID       string
		Existing bool
	}
	if err := json.Unmarshal([]byte(out), &answer); err != nil {
		t.Fatal(err)
	}
	return answer.ID, answer.Existing
}

func listOf(t *testing.T, env *testkit.Env, repo, query string) []recordJSON {
	t.Helper()
	res, out := env.Request(t, "GET", base+repo+"/blobs"+query, env.Idp.Agent(t), "")
	if res.StatusCode != 200 {
		t.Fatalf("list %s%s: %d %s", repo, query, res.StatusCode, out)
	}
	var answer listJSON
	if err := json.Unmarshal([]byte(out), &answer); err != nil {
		t.Fatal(err)
	}
	if answer.Records == nil {
		t.Fatalf("list %s%s: no records array: %s", repo, query, out)
	}
	return answer.Records
}

func TestSniff(t *testing.T) {
	for _, c := range []struct {
		name  string
		head  []byte
		claim string
		want  string
	}{
		{"png", png(1, 1, 0), "", "image/png"},
		{"png beats a lying claim", png(1, 1, 0), "image/jpeg", "image/png"},
		{"gif87a", []byte("GIF87arest"), "", "image/gif"},
		{"gif89a beats a lying claim", []byte("GIF89arest"), "image/png", "image/gif"},
		{"jpeg", []byte{0xff, 0xd8, 0xff, 0xe0, 1}, "application/json", "image/jpeg"},
		{"webm", []byte{0x1a, 0x45, 0xdf, 0xa3, 1}, "", "video/webm"},
		{"mp4", []byte("\x00\x00\x00\x18ftypmp42"), "", "video/mp4"},
		{"mp4 needs 8 bytes", []byte("\x00\x00\x00\x18fty"), "", ""},
		{"woff2", []byte("wOF2rest"), "", "font/woff2"},
		{"html claim", []byte("<!doctype html><svg>"), "Text/HTML; charset=utf-8", "text/html"},
		{"json claim", []byte("{}"), " application/json ", "application/json"},
		{"svg", []byte("  \n<svg xmlns"), "", "image/svg+xml"},
		{"xml prolog", []byte("<?xml version"), "image/png", "image/svg+xml"},
		{"svg anywhere", []byte("<!-- x --><svg"), "text/plain", "image/svg+xml"},
		{"the claim", []byte("plain"), "Text/Plain; charset=x", "text/plain"},
		{"nothing", []byte("plain"), "", ""},
		{"empty with a claim", nil, "application/json", "application/json"},
	} {
		if got := sniff(c.head, c.claim); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

func TestParseFilter(t *testing.T) {
	for query, want := range map[string]string{
		"":                                   "",
		"latest":                             "",
		"accessed-before=yesterday":          "accessed-before must be an ISO-8601 instant",
		"created-after=2026-13-01T00:00:00Z": "created-after must be an ISO-8601 instant",
		"min-size=big":                       "min-size must be an integer",
		"max-size=1.5":                       "max-size must be an integer",
		"never-accessed=maybe":               "never-accessed must be true or false",
		"never-accessed=TRUE":                "",
		"min-size=-1":                        "size bounds must be non-negative",
		"max-size=-1":                        "size bounds must be non-negative",
		"min-size=5&max-size=4":              "min-size must not exceed max-size",
		"min-size=4&max-size=4":              "",
		"accessed-after=2026-12-02T00:00:00Z&accessed-before=2026-12-01T00:00:00Z": "accessed-after must not exceed accessed-before",
		"created-after=2026-12-02T00:00:00Z&created-before=2026-12-01T00:00:00Z":   "created-after must not exceed created-before",
		"never-accessed=true&accessed-after=2026-12-01T00:00:00Z":                  "never-accessed=true cannot be combined with access bounds",
		"never-accessed=false&accessed-after=2026-12-01T00:00:00.123456Z":          "",
		"min-size=&accessed-after=%20&never-accessed=":                             "",
		"unknown=1": "",
	} {
		values, _ := url.ParseQuery(query)
		if _, got := parseFilter(values); got != want {
			t.Errorf("?%s: %q, want %q", query, got, want)
		}
	}
	for query, want := range map[string]bool{"latest": true, "latest=": true, "latest=TRUE": true, "latest=1": false, "latest=false": false, "x=1": false} {
		values, _ := url.ParseQuery(query)
		if f, _ := parseFilter(values); f.latest != want {
			t.Errorf("?%s: latest %v, want %v", query, f.latest, want)
		}
	}
}

// Every refusal of an upload, with the Java service's sentence.
func TestUploadRules(t *testing.T) {
	env := start(t, nil)
	ci := env.Idp.CIRun(t)
	long := strings.Repeat("v", 4001)
	many := map[string]string{}
	for i := range 33 {
		many["k"+string(rune('a'+i%26))+string(rune('a'+i/26))] = "v"
	}
	for _, c := range []struct {
		name, repo, contentType string
		meta                    map[string]string
		body                    []byte
		status                  int
		message                 string
	}{
		{"an unknown repository", "nope", "image/png", baselineMeta, png(1, 1, 0), 404, "No such artifacts repository: nope"},
		{"a metadata value over 4000 characters", "ci-baselines", "image/png", with(baselineMeta, "note", long), png(1, 1, 0), 400, "metadata value for 'note' longer than 4000 characters"},
		{"a metadata key over 255 characters", "ci-baselines", "image/png", with(baselineMeta, strings.Repeat("k", 256), "v"), png(1, 1, 0), 400, "metadata key longer than 255 characters: " + strings.Repeat("k", 256)},
		{"more than 32 keys", "ci-baselines", "image/png", many, png(1, 1, 0), 400, "more than 32 metadata keys"},
		{"the metadata limits come before the repository", "nope", "image/png", many, png(1, 1, 0), 400, "more than 32 metadata keys"},
		{"no type to find", "ci-baselines", "", baselineMeta, []byte("plain"), 400, "Could not determine media type (no magic-byte signature and no usable Content-Type)"},
		{"a type the repository does not take", "ci-baselines", "", baselineMeta, []byte{0xff, 0xd8, 0xff, 0xe0}, 400, "Media type image/jpeg is not accepted by a CI_BASELINES repository (allowed: [application/json, font/woff2, image/gif, image/png, text/html])"},
		{"a video in the screenshots", "ci-screenshots", "", screenshotMeta, []byte("\x00\x00\x00\x18ftypmp42"), 400, "Media type video/mp4 is not accepted by a CI_SCREENSHOTS repository (allowed: [image/jpeg, image/png, image/svg+xml])"},
		{"a picture in the videos", "ci-videos", "", videoMeta, png(1, 1, 0), 400, "Media type image/png is not accepted by a CI_VIDEOS repository (allowed: [video/mp4, video/webm])"},
		{"a protocol repository takes no upload", "docs", "", baselineMeta, png(1, 1, 0), 400, "Media type image/png is not accepted by a DOCS repository (allowed: [])"},
		{"the type check comes before the keys", "ci-baselines", "text/plain", nil, []byte("plain"), 400, "Media type text/plain is not accepted by a CI_BASELINES repository (allowed: [application/json, font/woff2, image/gif, image/png, text/html])"},
		{"a missing key", "ci-baselines", "image/png", without(baselineMeta, "qits.path"), png(1, 1, 0), 400, "Missing required metadata key for a CI_BASELINES upload: qits.path"},
		{"a blank key", "ci-baselines", "image/png", with(baselineMeta, "git.repository.name", ""), png(1, 1, 0), 400, "Missing required metadata key for a CI_BASELINES upload: git.repository.name"},
		{"a screenshot without its flow", "ci-screenshots", "image/png", without(screenshotMeta, "qits.userflow.name"), png(1, 1, 0), 400, "Missing required metadata key for a CI_SCREENSHOTS upload: qits.userflow.name"},
		{"a video without its length", "ci-videos", "video/webm", without(videoMeta, "media.resolution.length"), []byte{0x1a, 0x45, 0xdf, 0xa3}, 400, "Missing required metadata key for a CI_VIDEOS upload: media.resolution.length"},
		{"a PNG of another size", "ci-screenshots", "image/png", with(screenshotMeta, "media.resolution.width", " 2 "), png(1, 3, 0), 400, "PNG dimensions 1x3 do not match the supplied media.resolution 2x1"},
	} {
		res, out := post(t, env, c.repo, ci, c.contentType, c.meta, bytes.NewReader(c.body))
		var body struct{ Message string }
		_ = json.Unmarshal([]byte(out), &body)
		if res.StatusCode != c.status || body.Message != c.message || res.Header.Get("Content-Type") != "application/json" {
			t.Errorf("%s: %d %s", c.name, res.StatusCode, out)
		}
	}
	// A refusal stores nothing.
	left, _ := os.ReadDir(filepath.Join(env.Data, "blobs"))
	if len(left) != 0 || len(listOf(t, env, "ci-baselines", "")) != 0 {
		t.Errorf("a refused upload left something: %v", left)
	}

	// Uploads that pass.
	for _, c := range []struct {
		name, repo, contentType string
		meta                    map[string]string
		body                    []byte
		media                   string
	}{
		{"a PNG whose size is not a number is not checked", "ci-screenshots", "", with(screenshotMeta, "media.resolution.width", "wide"), png(9, 9, 1), "image/png"},
		{"a PNG of the stated size", "ci-screenshots", "image/jpeg", screenshotMeta, png(1, 1, 2), "image/png"},
		{"a short PNG is not checked", "ci-screenshots", "", with(screenshotMeta, "media.resolution.width", "5"), png(1, 1, 0)[:20], "image/png"},
		{"a baseline PNG sends no size", "ci-baselines", "image/png", baselineMeta, png(4, 4, 3), "image/png"},
		{"a baseline GIF", "ci-baselines", "", baselineMeta, []byte("GIF89a\x01\x00\x01\x00"), "image/gif"},
		{"an SVG", "ci-screenshots", "image/png", screenshotMeta, []byte("<svg xmlns='http://www.w3.org/2000/svg'/>"), "image/svg+xml"},
		{"a video", "ci-videos", "", videoMeta, []byte("\x00\x00\x00\x18ftypmp42rest"), "video/mp4"},
		{"a frozen page", "ci-baselines", "text/html; charset=utf-8", baselineMeta, []byte("<html><svg/></html>"), "text/html"},
		{"an empty JSON baseline", "ci-baselines", "application/json", baselineMeta, nil, "application/json"},
		{"a font", "ci-baselines", "", baselineMeta, []byte("wOF2font"), "font/woff2"},
	} {
		id, _ := uploadOK(t, env, c.repo, c.contentType, c.meta, c.body)
		if id != sha(c.body) {
			t.Errorf("%s: id %s, want the SHA-256 of the body", c.name, id)
		}
		res, out := env.Request(t, "GET", base+c.repo+"/blobs/"+id, env.Idp.Agent(t), "")
		if res.StatusCode != 200 || out != string(c.body) || res.Header.Get("Content-Type") != c.media {
			t.Errorf("%s: read %d %q as %q", c.name, res.StatusCode, out, res.Header.Get("Content-Type"))
		}
		if _, err := os.Stat(filepath.Join(env.Data, "blobs", c.repo, id[:2], id)); err != nil {
			t.Errorf("%s: the file is not at its path: %v", c.name, err)
		}
	}
}

// Who may call, as the Java service's tests have it.
func TestRoles(t *testing.T) {
	env := start(t, nil)
	other := env.Idp.Mint(t, []string{"qits:git:external"}, nil)
	id, _ := uploadOK(t, env, "ci-baselines", "image/png", baselineMeta, png(1, 1, 0))
	for _, c := range []struct {
		name, method, path, bearer string
		want                       int
	}{
		{"an agent may not upload", "POST", "ci-baselines/blobs", env.Idp.Agent(t), 403},
		{"an admin may not upload", "POST", "ci-baselines/blobs", env.Idp.Admin(t), 403},
		{"an upload without a token", "POST", "ci-baselines/blobs", "", 401},
		{"an agent lists", "GET", "ci-baselines/blobs", env.Idp.Agent(t), 200},
		{"an admin lists", "GET", "ci-baselines/blobs", env.Idp.Admin(t), 200},
		{"a CI run lists", "GET", "ci-baselines/blobs", env.Idp.CIRun(t), 200},
		{"a service lists", "GET", "ci-baselines/blobs", env.Idp.System(t), 200},
		{"another role lists nothing", "GET", "ci-baselines/blobs", other, 403},
		{"a list without a token", "GET", "ci-baselines/blobs", "", 401},
		{"an agent reads", "GET", "ci-baselines/blobs/" + id, env.Idp.Agent(t), 200},
		{"a CI run asks", "HEAD", "ci-baselines/blobs/" + id, env.Idp.CIRun(t), 200},
		{"another role reads nothing", "GET", "ci-baselines/blobs/" + id, other, 403},
		{"a HEAD without a token", "HEAD", "ci-baselines/blobs/" + id, "", 401},
		{"no DELETE", "DELETE", "ci-baselines/blobs/" + id, env.Idp.System(t), 405},
	} {
		res, out := env.Request(t, c.method, base+c.path, c.bearer, "")
		if res.StatusCode != c.want {
			t.Errorf("%s: %d %s, want %d", c.name, res.StatusCode, out, c.want)
		}
	}
}

func TestReadAndList(t *testing.T) {
	env := start(t, nil)
	agent := env.Idp.Agent(t)
	body := png(1, 1, 40)
	id, existing := uploadOK(t, env, "ci-baselines", "image/png", baselineMeta, body)
	if existing {
		t.Error("the first upload says existing")
	}
	// The same bytes again: 201, the same id, existing, and a second record.
	if again, existing := uploadOK(t, env, "ci-baselines", "image/png", with(baselineMeta, "qits.path", "other.png"), body); again != id || !existing {
		t.Errorf("the same bytes again: %s existing=%v", again, existing)
	}
	// The same bytes in another repository: its own file, and existing (the dedupe is global).
	if _, existing := uploadOK(t, env, "ci-screenshots", "", screenshotMeta, body); !existing {
		t.Error("the same bytes in another repository do not say existing")
	}
	other, _ := uploadOK(t, env, "ci-screenshots", "", with(screenshotMeta, "git.branch.name", "feature/x"), png(1, 1, 7))

	records := listOf(t, env, "ci-baselines", "")
	if len(records) != 2 || records[0].ID != id || records[1].ID != id || records[0].Metadata["qits.path"] != "other.png" {
		t.Fatalf("the list: %+v", records)
	}
	first := records[1]
	if first.Repository != "ci-baselines" || first.Mediatype != "image/png" || first.Size != int64(len(body)) || string(first.AccessedAt) != "null" ||
		first.Metadata["mediatype"] != "image/png" || `"`+first.Metadata["created-at"]+`"` != string(first.CreatedAt) || first.Metadata["git.repository.name"] != "qits-landing-app" {
		t.Errorf("the record: %+v", first)
	}
	// The exact bytes of an answer: key order, the explicit null.
	created := strings.Trim(string(records[0].CreatedAt), `"`)
	_, raw := env.Request(t, "GET", base+"ci-baselines/blobs?meta.qits.path=other.png", agent, "")
	want := `{"records":[{"id":"` + id + `","repository":"ci-baselines","mediatype":"image/png","size":` + itoa(len(body)) +
		`,"createdAt":"` + created + `","accessedAt":null,"metadata":{"created-at":"` + created +
		`","git.repository.name":"qits-landing-app","mediatype":"image/png","qits.path":"other.png"}}]}`
	if raw != want {
		t.Errorf("the list body:\n%s\nwant\n%s", raw, want)
	}

	// GET and HEAD: the whole file, three headers, nothing more.
	for _, method := range []string{"GET", "HEAD"} {
		req, _ := http.NewRequest(method, env.URL+base+"ci-baselines/blobs/"+id, nil)
		req.Header.Set("Authorization", "Bearer "+agent)
		req.Header.Set("Range", "bytes=0-3")
		req.Header.Set("If-None-Match", `"`+id+`"`)
		res, out := env.Do(t, req)
		if res.StatusCode != 200 || res.Header.Get("Content-Type") != "image/png" || res.Header.Get("Content-Length") != itoa(len(body)) ||
			res.Header.Get("Cache-Control") != "public, max-age=31536000, immutable" {
			t.Errorf("%s: %d %v", method, res.StatusCode, res.Header)
		}
		for _, absent := range []string{"ETag", "Last-Modified", "Accept-Ranges", "Content-Disposition", "Docker-Content-Digest", "Content-Range"} {
			if res.Header.Get(absent) != "" {
				t.Errorf("%s sends %s", method, absent)
			}
		}
		if method == "GET" && out != string(body) || method == "HEAD" && out != "" {
			t.Errorf("%s body: %d bytes", method, len(out))
		}
	}
	// A read is visible at once, on every record of the blob in that repository only.
	for _, rec := range listOf(t, env, "ci-baselines", "") {
		if rec.AccessedAt == nil {
			t.Errorf("a read did not move accessedAt: %+v", rec)
		}
	}
	for _, rec := range listOf(t, env, "ci-screenshots", "") {
		if string(rec.AccessedAt) != "null" {
			t.Errorf("a read moved accessedAt in another repository: %+v", rec)
		}
	}

	// The 404s.
	for path, message := range map[string]string{
		"nope/blobs/" + id:                              "No such artifacts repository: nope",
		"ci-videos/blobs/" + id:                         "No such blob in repository ci-videos: " + id,
		"ci-baselines/blobs/" + strings.ToUpper(id):     "No such blob in repository ci-baselines: " + strings.ToUpper(id),
		"ci-baselines/blobs/not-a-hash":                 "No such blob in repository ci-baselines: not-a-hash",
		"ci-baselines/blobs/" + strings.Repeat("0", 64): "No such blob in repository ci-baselines: " + strings.Repeat("0", 64),
		"docs/blobs/" + id:                              "No such blob in repository docs: " + id,
		"nope/blobs":                                    "No such artifacts repository: nope",
	} {
		res, out := env.Request(t, "GET", base+path, agent, "")
		if res.StatusCode != 404 || out != `{"message":"`+message+`"}` {
			t.Errorf("GET %s: %d %s", path, res.StatusCode, out)
		}
	}
	if res, out := env.Request(t, "HEAD", base+"ci-baselines/blobs/not-a-hash", agent, ""); res.StatusCode != 404 || out != "" {
		t.Errorf("HEAD of a malformed id: %d %q", res.StatusCode, out)
	}
	// The row is there and the file is gone.
	gone, _ := uploadOK(t, env, "ci-baselines", "", baselineMeta, []byte("wOF2gone"))
	os.Remove(filepath.Join(env.Data, "blobs", "ci-baselines", gone[:2], gone))
	if res, out := env.Request(t, "GET", base+"ci-baselines/blobs/"+gone, agent, ""); res.StatusCode != 404 || out != `{"message":"No such blob: `+gone+`"}` {
		t.Errorf("a blob whose file is gone: %d %s", res.StatusCode, out)
	}

	// Filters.
	count := func(repo, query string) int { return len(listOf(t, env, repo, query)) }
	for query, want := range map[string]int{
		"":                           2,
		"?meta.git.branch.name=main": 1,
		"?meta.git.branch.name=Main": 0,
		"?meta.Git.branch.name=main": 0,
		"?meta.git.branch.name=main&meta.qits.userflow.name=story-flow": 1,
		"?meta.git.branch.name=main&meta.qits.userflow.name=other":      0,
		"?meta.nope=x":              0,
		"?meta.mediatype=image/png": 2,
		"?latest":                   2,
		"?latest=true&meta.git.branch.name=feature/x":                             1,
		"?never-accessed=true":                                                    2,
		"?never-accessed=false":                                                   0,
		"?accessed-after=2000-01-01T00:00:00Z":                                    0,
		"?created-after=2000-01-01T00:00:00Z&created-before=2999-01-01T00:00:00Z": 2,
		"?created-before=2000-01-01T00:00:00Z":                                    0,
		"?min-size=" + itoa(len(body)):                                            1,
		"?max-size=" + itoa(len(body)-1):                                          1,
		"?min-size=31&max-size=31":                                                1,
		"?unknown=1":                                                              2,
	} {
		if got := count("ci-screenshots", query); got != want {
			t.Errorf("ci-screenshots%s: %d records, want %d", query, got, want)
		}
	}
	// latest keeps the newest record per branch and flow. Baselines carry
	// neither key, so the whole list becomes one record.
	uploadOK(t, env, "ci-screenshots", "", screenshotMeta, png(1, 1, 9))
	latest := listOf(t, env, "ci-screenshots", "?latest")
	if len(latest) != 2 || latest[0].Size != 33 || latest[1].ID != other {
		t.Errorf("latest: %+v", latest)
	}
	if got := count("ci-baselines", "?latest="); got != 1 {
		t.Errorf("latest on the baselines: %d", got)
	}
	if got := count("ci-baselines", "?never-accessed=false"); got != 2 {
		t.Errorf("the read baselines: %d", got)
	}
	// A repository of a protocol type lists nothing.
	if _, raw := env.Request(t, "GET", base+"docs/blobs", agent, ""); raw != `{"records":[]}` {
		t.Errorf("the list of a docs repository: %s", raw)
	}
	if res, out := env.Request(t, "GET", base+"ci-baselines/blobs?min-size=x", agent, ""); res.StatusCode != 400 || out != `{"message":"min-size must be an integer"}` {
		t.Errorf("a bad filter: %d %s", res.StatusCode, out)
	}

	// The Go API for the GC and the explorer.
	ctx := context.Background()
	recs, err := List(ctx, env.Pool, "ci-baselines")
	if err != nil || len(recs) != 3 || recs[2].BlobID != id || recs[2].Path != "blobs/ci-baselines/"+id[:2]+"/"+id || recs[2].StoredAt.IsZero() ||
		recs[2].Source != SourcePublish || recs[2].AccessedAt == nil || recs[2].Meta["qits.path"] == "" {
		t.Fatalf("List: %+v %v", recs, err)
	}
	if n, size, err := Count(ctx, env.Pool, "ci-baselines"); err != nil || n != 3 || size != int64(len(body))+8 {
		t.Errorf("Count: %d %d %v", n, size, err)
	}
	_, out := env.Request(t, "GET", "/artifacts/api/repositories", agent, "")
	if !strings.Contains(out, `"name":"ci-baselines","type":"ci-baselines"`) || !strings.Contains(out, `"itemCount":3,"sizeBytes":`+itoa(len(body)+8)) {
		t.Errorf("the repository list: %s", out)
	}
	if had, err := Delete(ctx, env.Deps, "ci-baselines", id); err != nil || !had {
		t.Fatalf("Delete: %v %v", had, err)
	}
	if res, _ := env.Request(t, "GET", base+"ci-baselines/blobs/"+id, agent, ""); res.StatusCode != 404 {
		t.Errorf("a deleted blob still reads: %d", res.StatusCode)
	}
	if _, err := os.Stat(filepath.Join(env.Data, "blobs", "ci-baselines", id[:2], id)); !os.IsNotExist(err) {
		t.Errorf("a deleted blob's file is still there: %v", err)
	}
	if count("ci-baselines", "") != 1 {
		t.Error("a deleted blob's records are still listed")
	}
	if res, _ := env.Request(t, "GET", base+"ci-screenshots/blobs/"+id, agent, ""); res.StatusCode != 200 {
		t.Errorf("Delete reached into another repository: %d", res.StatusCode)
	}
	if had, err := Delete(ctx, env.Deps, "ci-baselines", id); err != nil || had {
		t.Errorf("a second Delete: %v %v", had, err)
	}
}

// chunked hides the length of a body, so the request is sent chunked.
type chunked struct{ io.Reader }

// The two kinds of 413: the type's cap answers with a message, the global
// ceiling with no body.
func TestCaps(t *testing.T) {
	p := profiles[repositories.CIBaselines.Key]
	old := p.maxBytes
	p.maxBytes = 1000
	t.Cleanup(func() { p.maxBytes = old })
	env := start(t, func(c *config.Config) { c.Limits.Body = 5000 })
	ci := env.Idp.CIRun(t)
	body := func(n int) []byte { return append([]byte("wOF2"), bytes.Repeat([]byte{1}, n-4)...) }

	if res, out := post(t, env, "ci-baselines", ci, "", baselineMeta, bytes.NewReader(body(1000))); res.StatusCode != 201 {
		t.Errorf("exactly the cap: %d %s", res.StatusCode, out)
	}
	if res, out := post(t, env, "ci-baselines", ci, "", baselineMeta, chunked{bytes.NewReader(body(1000))}); res.StatusCode != 201 {
		t.Errorf("exactly the cap, chunked: %d %s", res.StatusCode, out)
	}
	const capMessage = `{"message":"Upload exceeds the repository type's size cap of 1000 bytes"}`
	for name, r := range map[string]io.Reader{"declared": bytes.NewReader(body(1001)), "chunked": chunked{bytes.NewReader(body(1001))}} {
		res, out := post(t, env, "ci-baselines", ci, "", baselineMeta, r)
		if res.StatusCode != 413 || out != capMessage || !res.Close {
			t.Errorf("one byte over the cap, %s: %d %q close=%v", name, res.StatusCode, out, res.Close)
		}
	}
	for name, r := range map[string]io.Reader{"declared": bytes.NewReader(body(5001)), "chunked": chunked{bytes.NewReader(body(5001))}} {
		p.maxBytes = 1 << 20 // the ceiling is the lower limit now
		res, out := post(t, env, "ci-baselines", ci, "", baselineMeta, r)
		if res.StatusCode != 413 || out != "" || !res.Close {
			t.Errorf("over the global ceiling, %s: %d %q close=%v", name, res.StatusCode, out, res.Close)
		}
		p.maxBytes = 1000
	}
	if got := len(listOf(t, env, "ci-baselines", "")); got != 2 {
		t.Errorf("records after the refused uploads: %d", got)
	}
	tmp, _ := os.ReadDir(filepath.Join(env.Data, ".tmp"))
	if len(tmp) != 0 {
		t.Errorf("a refused upload left temp files: %v", tmp)
	}
}
