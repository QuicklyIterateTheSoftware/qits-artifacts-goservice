package blobs

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-integrations-golib/auth"
)

// The Java service's golden masters for the four blob operations, replayed:
// status, the recorded headers, and the answer file byte for byte.
func TestGoldenMasters(t *testing.T) {
	raw, err := os.ReadFile("testdata/golden-masters.json")
	if err != nil {
		t.Fatal(err)
	}
	var states []struct {
		Name       string
		Params     map[string]string
		Operations []struct {
			OperationID, Method, Path, ContentType, BodyBase64, Expected string
			Headers, ResponseHeaders                                     map[string]string
			Status                                                       int
		}
	}
	if err := json.Unmarshal(raw, &states); err != nil {
		t.Fatal(err)
	}
	fill := func(s string, params map[string]string) string {
		for k, v := range params {
			s = strings.ReplaceAll(s, "{"+k+"}", v)
		}
		return s
	}
	replayed := 0
	for _, state := range states {
		env := start(t, nil)
		// The state, seeded as the Java provider states seed it.
		if state.Name == "a ci-baselines repository holding a blob" {
			id, _ := uploadOK(t, env, "ci-baselines", "image/png",
				map[string]string{"git.repository.name": "contract-baselines-app", "qits.path": "baselines/contract/held.png"}, contractPNG(0x30130002))
			if id != state.Params["id"] {
				t.Fatalf("the held fixture hashes to %s, the golden master names %s", id, state.Params["id"])
			}
		}
		for _, op := range state.Operations {
			var body io.Reader
			if op.BodyBase64 != "" {
				b, err := base64.StdEncoding.DecodeString(op.BodyBase64)
				if err != nil {
					t.Fatal(err)
				}
				body = bytes.NewReader(b)
			}
			req, _ := http.NewRequest(op.Method, env.URL+fill(op.Path, state.Params), body)
			// The recorder's rule: a CI run uploads, an admin does the rest.
			bearer := env.Idp.Admin(t)
			if op.Method == "POST" {
				bearer = env.Idp.CIRun(t)
			}
			req.Header.Set("Authorization", "Bearer "+bearer)
			if op.ContentType != "" {
				req.Header.Set("Content-Type", op.ContentType)
			}
			for k, v := range op.Headers {
				req.Header[k] = []string{fill(v, state.Params)}
			}
			res, out := env.Do(t, req)
			name := state.Name + " / " + op.OperationID
			if res.StatusCode != op.Status {
				t.Errorf("%s: status %d %s, want %d", name, res.StatusCode, out, op.Status)
			}
			for k, v := range op.ResponseHeaders {
				if res.Header.Get(k) != v {
					t.Errorf("%s: %s is %q, want %q", name, k, res.Header.Get(k), v)
				}
			}
			if op.Expected != "" {
				// The recorder drops `existing` (it depends on earlier calls)
				// and writes JSON with two spaces and a newline.
				out = strings.Replace(out, `,"existing":false`, "", 1)
				var pretty bytes.Buffer
				if err := json.Indent(&pretty, []byte(out), "", "  "); err != nil {
					t.Fatalf("%s: %v in %s", name, err, out)
				}
				got := pretty.String() + "\n"
				if got != op.Expected {
					t.Errorf("%s:\n%s\nwant\n%s", name, got, op.Expected)
				}
			}
			replayed++
		}
	}
	if replayed != 7 {
		t.Errorf("replayed %d operations, want 7", replayed)
	}
}

// Two processes on one volume upload the same bytes at once: every upload
// passes, there is one file, and each upload has its record.
func TestTwoWriters(t *testing.T) {
	env := start(t, nil)
	ci := env.Idp.CIRun(t)
	body := png(1, 1, 300_000)
	id := sha(body)

	// The second process: its own view of the volume, the same database.
	volume, err := blobfs.Open(env.Data)
	if err != nil {
		t.Fatal(err)
	}
	second := *env.Deps
	second.Volume = volume
	second.Files = &files.Files{Volume: volume, DB: env.Pool}
	other := &handlers{&second}

	const each = 6
	var wg sync.WaitGroup
	var failed atomic.Int32
	for i := range each {
		wg.Add(2)
		go func() {
			defer wg.Done()
			res, out := post(t, env, "ci-baselines", ci, "image/png", with(baselineMeta, "writer", "first"), bytes.NewReader(body))
			if res.StatusCode != 201 || !strings.Contains(out, id) {
				failed.Add(1)
				t.Errorf("first writer %d: %d %s", i, res.StatusCode, out)
			}
		}()
		go func() {
			defer wg.Done()
			req := httptest.NewRequest("POST", base+"ci-baselines/blobs", bytes.NewReader(body))
			req.SetPathValue("repo", "ci-baselines")
			req.Header.Set("Content-Type", "image/png")
			req.Header["X-Artifacts-Meta-git.repository.name"] = []string{"qits-landing-app"}
			req.Header["X-Artifacts-Meta-qits.path"] = []string{"p.png"}
			req = req.WithContext(auth.WithClaims(req.Context(), &auth.Claims{Subject: "ci-run-2"}))
			w := httptest.NewRecorder()
			other.upload(w, req)
			if w.Code != 201 || !strings.Contains(w.Body.String(), id) {
				failed.Add(1)
				t.Errorf("second writer %d: %d %s", i, w.Code, w.Body)
			}
		}()
	}
	wg.Wait()
	if failed.Load() > 0 {
		t.FailNow()
	}
	records := listOf(t, env, "ci-baselines", "")
	if len(records) != 2*each {
		t.Errorf("%d records, want %d", len(records), 2*each)
	}
	entries, _ := os.ReadDir(filepath.Join(env.Data, "blobs", "ci-baselines", id[:2]))
	if len(entries) != 1 || entries[0].Name() != id {
		t.Errorf("the files: %v", entries)
	}
	if tmp, _ := os.ReadDir(filepath.Join(env.Data, ".tmp")); len(tmp) != 0 {
		t.Errorf("temp files left: %v", tmp)
	}
	if res, out := env.Request(t, "GET", base+"ci-baselines/blobs/"+id, ci, ""); res.StatusCode != 200 || out != string(body) {
		t.Errorf("the blob after the race: %d, %d bytes", res.StatusCode, len(out))
	}
	if _, size, _ := Count(context.Background(), env.Pool, "ci-baselines"); size != int64(len(body)) {
		t.Errorf("distinct bytes: %d", size)
	}
}

// pattern is a body of n bytes that is never in memory as a whole.
type pattern struct{ left int }

func (p *pattern) Read(b []byte) (int, error) {
	if p.left == 0 {
		return 0, io.EOF
	}
	n := min(len(b), p.left)
	for i := range b[:n] {
		b[i] = byte(p.left + i)
	}
	p.left -= n
	return n, nil
}

// An upload and a download stream: the service allocates far less than the
// body's size.
func TestBoundedMemory(t *testing.T) {
	env := start(t, nil)
	const size = 48 << 20
	req, _ := http.NewRequest("POST", env.URL+base+"ci-baselines/blobs", &pattern{left: size})
	req.Header.Set("Authorization", "Bearer "+env.Idp.CIRun(t))
	req.Header.Set("Content-Type", "application/json")
	req.Header["X-Artifacts-Meta-git.repository.name"] = []string{"a"}
	req.Header["X-Artifacts-Meta-qits.path"] = []string{"b"}
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var answer struct{ ID string }
	_ = json.NewDecoder(res.Body).Decode(&answer)
	res.Body.Close()
	if res.StatusCode != 201 {
		t.Fatalf("upload: %d", res.StatusCode)
	}
	get, _ := http.NewRequest("GET", env.URL+base+"ci-baselines/blobs/"+answer.ID, nil)
	get.Header.Set("Authorization", "Bearer "+env.Idp.Agent(t))
	res, err = http.DefaultClient.Do(get)
	if err != nil {
		t.Fatal(err)
	}
	n, _ := io.Copy(io.Discard, res.Body)
	res.Body.Close()
	runtime.ReadMemStats(&after)
	if n != size {
		t.Fatalf("read %d bytes, want %d", n, size)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > size/4 {
		t.Errorf("%d bytes allocated for a body of %d: the body was buffered", allocated, size)
	}
}

// A record copied from the retired Java service (source 'upstream') lists
// like any other record.
func TestRecordsOfTheJavaStore(t *testing.T) {
	env := start(t, nil)
	created := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	if _, err := env.Pool.Exec(context.Background(), `INSERT INTO blobs_record (id, repository, blob_id, mediatype, size_bytes, created_at, source, meta)
		VALUES ($1, 'ci-baselines', $2, 'image/png', 5, $3, 'upstream', '{"qits.path":"old.png"}')`,
		newRowID(created), strings.Repeat("a", 64), created); err != nil {
		t.Fatal(err)
	}
	got := listOf(t, env, "ci-baselines", "")
	if len(got) != 1 || got[0].ID != strings.Repeat("a", 64) || string(got[0].CreatedAt) != `"2026-11-01T10:00:00Z"` || got[0].Metadata["qits.path"] != "old.png" {
		t.Errorf("the list: %+v", got)
	}
	if n, _, _ := Count(context.Background(), env.Pool, "ci-baselines"); n != 1 {
		t.Errorf("Count: %d", n)
	}
}
