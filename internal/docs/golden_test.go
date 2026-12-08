package docs_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

// The golden masters of the Java service (testdata/golden-masters, copied
// from qits-artifacts-service/golden-masters: the states with an operation
// under /artifacts/docs). Each state is seeded from its own answer files,
// then every recorded operation is replayed and compared.

const goldenDir = "testdata/golden-masters"

type goldenOp struct {
	OperationID     string            `json:"operationId"`
	Method          string            `json:"method"`
	Path            string            `json:"path"`
	Query           map[string]string `json:"query"`
	BodyBase64      string            `json:"bodyBase64"`
	Headers         map[string]string `json:"headers"`
	Status          int               `json:"status"`
	File            string            `json:"file"`
	ResponseHeaders map[string]string `json:"responseHeaders"`
}

type goldenState struct {
	Name       string            `json:"name"`
	Slug       string            `json:"slug"`
	Params     map[string]string `json:"params"`
	Operations []goldenOp        `json:"operations"`
}

// goldenVersion is a version as the golden answers describe it.
type goldenVersion struct {
	Name        string            `json:"name"`
	Version     string            `json:"version"`
	FileCount   int               `json:"fileCount"`
	TotalBytes  int64             `json:"totalBytes"`
	PublishedAt string            `json:"publishedAt"`
	Metadata    map[string]string `json:"metadata"`
	Files       []string          `json:"files"`
}

// seed is one version to publish before a state's operations run.
type seed struct {
	site, version string
	fileCount     int
	totalBytes    int64
	publishedAt   string
	meta          map[string]string
	files         []string          // the file names, when a golden answer lists them
	known         map[string][]byte // path to content, where a golden answer holds it
}

var filePathRE = regexp.MustCompile(`^/artifacts/docs/docs/(.+)/-/([^/]+)/(.+)$`)

// The contract docs bundle of the recorded putDocs body holds this one file.
const contractIndex = "<!doctype html><title>contract docs</title>\n"

func resolve(template string, params map[string]string) string {
	for k, v := range params {
		template = strings.ReplaceAll(template, "{"+k+"}", v)
	}
	return template
}

// pathEncoded is the recorder's path encoding: the unreserved characters and
// -._~!$&'()*+,;=:@/% stay, anything else becomes %XX.
func pathEncoded(path string) string {
	var b strings.Builder
	for _, c := range []byte(path) {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', strings.IndexByte("-._~!$&'()*+,;=:@/%", c) >= 0:
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func TestGoldenMasters(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(goldenDir, "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	var index struct {
		States []goldenState `json:"states"`
	}
	if err := json.Unmarshal(raw, &index); err != nil {
		t.Fatal(err)
	}
	replayed := 0
	for _, state := range index.States {
		t.Run(state.Slug, func(t *testing.T) {
			env := start(t, nil, nil)
			unknownBytes := seedState(t, env, state)
			for _, op := range state.Operations {
				replay(t, env, state, op, unknownBytes)
				replayed++
			}
		})
	}
	if replayed != 45 {
		t.Errorf("replayed %d operations, the index has 45 under /artifacts/docs", replayed)
	}
}

// seedState publishes what the state's golden answers describe. It returns
// the request paths of files whose real bytes the golden masters do not
// hold (their ETag and, for JSON, their exact bytes cannot be compared).
func seedState(t *testing.T, env *testkit.Env, state goldenState) map[string]bool {
	t.Helper()
	seeds := map[string]*seed{}
	var order []string
	get := func(site, version string) *seed {
		key := site + "\x00" + version
		if seeds[key] == nil {
			seeds[key] = &seed{site: site, version: version, known: map[string][]byte{}}
			order = append(order, key)
		}
		return seeds[key]
	}
	describe := func(v goldenVersion) *seed {
		s := get(v.Name, v.Version)
		s.fileCount, s.totalBytes, s.publishedAt, s.meta = v.FileCount, v.TotalBytes, v.PublishedAt, v.Metadata
		if v.Files != nil {
			s.files = v.Files
		}
		return s
	}
	read := func(op goldenOp, v any) {
		raw, err := os.ReadFile(filepath.Join(goldenDir, op.File))
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, v); err != nil {
			t.Fatalf("%s: %v", op.File, err)
		}
	}
	unknownBytes := map[string]bool{}
	var catalogs []goldenOp
	for _, op := range state.Operations {
		path := resolve(op.Path, state.Params)
		switch {
		case op.Status != 200:
		case op.OperationID == "listDocsVersions":
			var doc struct {
				Versions []goldenVersion `json:"versions"`
			}
			read(op, &doc)
			for _, v := range doc.Versions {
				describe(v)
			}
		case op.OperationID == "getDocsVersion":
			var v goldenVersion
			read(op, &v)
			describe(v)
		case op.OperationID == "listDocsSites":
			catalogs = append(catalogs, op)
		case op.OperationID == "getDocsFile":
			m := filePathRE.FindStringSubmatch(path)
			if m == nil {
				t.Fatalf("not a file path: %s", path)
			}
			s := get(m[1], m[2])
			var content []byte
			length := len(contractIndex)
			fmt.Sscanf(op.ResponseHeaders["Content-Length"], "%d", &length)
			switch {
			case m[3] == "index.html" && length == len(contractIndex):
				content = []byte(contractIndex)
			case op.File != "" && !strings.HasSuffix(op.File, ".json"):
				content, _ = os.ReadFile(filepath.Join(goldenDir, op.File)) // the raw bytes
			case op.File != "":
				// The golden file is the JSON printed again, not the bytes:
				// serve the same document, padded to the recorded length.
				var doc any
				read(op, &doc)
				var compact bytes.Buffer
				enc := json.NewEncoder(&compact)
				enc.SetEscapeHTML(false)
				_ = enc.Encode(doc)
				content = bytes.TrimSpace(compact.Bytes())
				if len(content) > length {
					t.Fatalf("%s: the document does not fit in %d bytes", op.File, length)
				}
				content = append(content, bytes.Repeat([]byte(" "), length-len(content))...)
				unknownBytes[path] = true
			default:
				content = bytes.Repeat([]byte("x"), length)
				unknownBytes[path] = true
			}
			s.known[m[3]] = content
		}
	}
	// The catalogs: every site with its version count and its newest version.
	for _, op := range catalogs {
		var doc struct {
			Sites []struct {
				Name              string  `json:"name"`
				VersionCount      int     `json:"versionCount"`
				LatestVersion     string  `json:"latestVersion"`
				LatestPublishedAt string  `json:"latestPublishedAt"`
				LatestRepository  *string `json:"latestRepository"`
			} `json:"sites"`
		}
		read(op, &doc)
		for _, site := range doc.Sites {
			latest := get(site.Name, site.LatestVersion)
			if latest.publishedAt == "" {
				latest.publishedAt = site.LatestPublishedAt
			}
			if latest.meta == nil && site.LatestRepository != nil {
				latest.meta = map[string]string{"git.repository.name": *site.LatestRepository}
			}
			have := 0
			for _, s := range seeds {
				if s.site == site.Name {
					have++
				}
			}
			newest, _ := time.Parse(time.RFC3339Nano, site.LatestPublishedAt)
			for i := have; i < site.VersionCount; i++ {
				older := get(site.Name, fmt.Sprintf("0.0.%d", i))
				older.publishedAt = newest.Add(-time.Duration(i) * time.Hour).Format(time.RFC3339Nano)
				older.meta = map[string]string{"git.repository.name": "an-older-repository"}
			}
		}
	}
	// Publish, oldest first, then stamp the publish time the golden answer shows.
	sort.SliceStable(order, func(i, j int) bool { return seeds[order[i]].publishedAt < seeds[order[j]].publishedAt })
	for _, key := range order {
		s := seeds[key]
		files := map[string]string{}
		var knownBytes int64
		for path, content := range s.known {
			files[path] = string(content)
			knownBytes += int64(len(content))
		}
		names := s.files
		for i := len(s.known); len(names) == 0 && i < max(s.fileCount, 1); i++ {
			files[fmt.Sprintf("filler-%d.bin", i)] = ""
		}
		for _, name := range names {
			if _, ok := files[name]; !ok {
				files[name] = ""
			}
		}
		// The bytes no golden answer holds go into one file without content.
		if rest := s.totalBytes - knownBytes; rest > 0 {
			var fillers []string
			for name := range files {
				if _, ok := s.known[name]; !ok {
					fillers = append(fillers, name)
				}
			}
			if len(fillers) == 0 {
				t.Fatalf("%s@%s: %d bytes with no file to hold them", s.site, s.version, rest)
			}
			sort.Strings(fillers)
			files[fillers[0]] = strings.Repeat("x", int(rest))
		}
		publish(t, env, s.site, s.version, site(t, files), s.meta)
		if s.publishedAt != "" {
			at, err := time.Parse(time.RFC3339Nano, s.publishedAt)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := env.Pool.Exec(context.Background(), `UPDATE docs_site SET published_at = $1 WHERE name = $2 AND version = $3`, at, s.site, s.version); err != nil {
				t.Fatal(err)
			}
		}
	}
	return unknownBytes
}

var instantRE = regexp.MustCompile(`"publishedAt":"[^"]*"`)

func replay(t *testing.T, env *testkit.Env, state goldenState, op goldenOp, unknownBytes map[string]bool) {
	t.Helper()
	logical := resolve(op.Path, state.Params)
	path := pathEncoded(logical)
	if len(op.Query) > 0 {
		q := url.Values{}
		for k, v := range op.Query {
			q.Set(k, resolve(v, state.Params))
		}
		path += "?" + q.Encode()
	}
	bearer := env.Idp.Agent(t)
	var body []byte
	if op.Method == "PUT" {
		bearer = env.Idp.CIRun(t)
		var err error
		if body, err = base64.StdEncoding.DecodeString(op.BodyBase64); err != nil {
			t.Fatal(err)
		}
	}
	res, got := send(t, env, op.Method, path, bearer, body, op.Headers)
	name := op.OperationID + " " + op.Method + " " + logical
	if res.StatusCode != op.Status {
		t.Errorf("%s: status %d, want %d (%s)", name, res.StatusCode, op.Status, got)
		return
	}
	for header, want := range op.ResponseHeaders {
		if header == "ETag" && unknownBytes[logical] {
			continue
		}
		if res.Header.Get(header) != want {
			t.Errorf("%s: %s is %q, want %q", name, header, res.Header.Get(header), want)
		}
	}
	if op.OperationID == "getDocsFile" && op.Status == 200 && !unknownBytes[logical] {
		sum := sha256.Sum256([]byte(got))
		if etag := `"` + hex.EncodeToString(sum[:]) + `"`; res.Header.Get("ETag") != etag {
			t.Errorf("%s: ETag %s is not the hash of the body %s", name, res.Header.Get("ETag"), etag)
		}
	}
	if op.File == "" {
		return
	}
	want, err := os.ReadFile(filepath.Join(goldenDir, op.File))
	if err != nil {
		t.Fatal(err)
	}
	switch {
	case op.OperationID == "getDocsFile" && strings.HasSuffix(op.File, ".json"):
		var a, b any
		if json.Unmarshal([]byte(got), &a) != nil || json.Unmarshal(want, &b) != nil || !reflect.DeepEqual(a, b) {
			t.Errorf("%s: the served document is not the golden one", name)
		}
	case op.OperationID == "getDocsFile":
		if got != string(want) {
			t.Errorf("%s: body\n%q\nwant\n%q", name, got, want)
		}
	default:
		if ct := res.Header.Get("Content-Type"); ct != "application/json; charset=utf-8" {
			t.Errorf("%s: Content-Type %q", name, ct)
		}
		if op.OperationID == "putDocs" { // the receipt's time is the recorder's frozen instant
			got = instantRE.ReplaceAllString(got, `"publishedAt":"2026-01-01T00:00:00Z"`)
		}
		// The golden file is the answer printed with two spaces and a
		// newline: key order, numbers and absent keys all show.
		var printed bytes.Buffer
		if err := json.Indent(&printed, []byte(got), "", "  "); err != nil {
			t.Fatalf("%s: not JSON: %s", name, got)
		}
		printed.WriteByte('\n')
		if printed.String() != string(want) {
			t.Errorf("%s: answer\n%s\nwant\n%s", name, printed.String(), want)
		}
	}
}
