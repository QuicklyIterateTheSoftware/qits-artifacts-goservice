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
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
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
		env := start(t, nil, nil)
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
	env := start(t, nil, nil)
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
	env := start(t, nil, nil)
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

// javaStore is a Java service that holds blobs and records of ci-baselines.
type javaStore struct {
	blobs   map[string][]byte
	records []recordJSON
	down    atomic.Bool
	gets    atomic.Int32
	query   atomic.Value
}

func (j *javaStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if j.down.Load() {
		http.Error(w, "down", http.StatusInternalServerError)
		return
	}
	const prefix = base + "ci-baselines/blobs"
	switch rest := strings.TrimPrefix(r.URL.Path, prefix); {
	case !strings.HasPrefix(r.URL.Path, prefix):
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(404)
		io.WriteString(w, `{"message":"No such artifacts repository"}`)
	case rest == "":
		j.query.Store(r.URL.RawQuery)
		out := listJSON{Records: []recordJSON{}}
		for _, rec := range j.records {
			if want := r.URL.Query().Get("meta.qits.path"); want == "" || rec.Metadata["qits.path"] == want {
				out.Records = append(out.Records, rec)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(out)
	case rest == "/broken":
	default:
		body, ok := j.blobs[strings.TrimPrefix(rest, "/")]
		if !ok {
			w.WriteHeader(404)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", cacheForever)
		if bytes.HasPrefix(body, []byte("short:")) {
			// A body that ends before its declared length.
			w.Header().Set("Content-Length", "5000")
			w.Write(body)
			return
		}
		w.Header().Set("Content-Length", itoa(len(body)))
		if r.Method == "GET" {
			j.gets.Add(1)
			w.Write(body)
		}
	}
}

func TestUpstream(t *testing.T) {
	old, lying, short := png(2, 2, 5000), png(3, 3, 100), []byte("short:"+strings.Repeat("x", 100))
	oldID, lyingID, shortID := sha(old), strings.Repeat("b", 64), strings.Repeat("c", 64)
	accessed := "2026-11-01T00:00:00Z"
	java := &javaStore{
		blobs: map[string][]byte{oldID: old, lyingID: lying, shortID: short},
		records: []recordJSON{
			{ID: oldID, Repository: "ci-baselines", MediaType: "image/png", Size: int64(len(old)), CreatedAt: "2026-12-01T10:00:00.123456Z",
				Metadata: map[string]string{"Git.Mixed": "kept", "qits.path": "old.png", "mediatype": "image/png", "created-at": "2026-12-01T10:00:00.123456Z"}},
			{ID: lyingID, Repository: "ci-baselines", MediaType: "image/png", Size: 5, CreatedAt: "2026-11-01T10:00:00Z", AccessedAt: &accessed,
				Metadata: map[string]string{"qits.path": "older.png"}},
		},
	}
	env := start(t, java, nil)
	agent := env.Idp.Agent(t)
	blob := func(method, id string) (*http.Response, string) {
		return env.Request(t, method, base+"ci-baselines/blobs/"+id, agent, "")
	}
	stored := func(id string) bool {
		_, err := env.Deps.Files.Get(context.Background(), "blobs/ci-baselines/"+id[:2]+"/"+id)
		return err == nil
	}

	// HEAD of a blob only the Java service has: answered, nothing stored.
	if res, _ := blob("HEAD", oldID); res.StatusCode != 200 || res.Header.Get("Content-Length") != itoa(len(old)) || res.Header.Get(upstream.Header) != "java" || stored(oldID) {
		t.Errorf("HEAD of a Java blob: %d %v", res.StatusCode, res.Header)
	}
	// GET: served from the Java service and kept.
	res, out := blob("GET", oldID)
	if res.StatusCode != 200 || out != string(old) || res.Header.Get("Content-Type") != "image/png" || res.Header.Get(upstream.Header) != "java" {
		t.Fatalf("copy on read: %d, %d bytes", res.StatusCode, len(out))
	}
	for range 300 {
		if stored(oldID) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	row, err := env.Deps.Files.Get(context.Background(), "blobs/ci-baselines/"+oldID[:2]+"/"+oldID)
	if err != nil || row.Source != files.SourceUpstream || *row.ContentType != "image/png" || row.Sha256 != oldID {
		t.Fatalf("the copied row: %+v %v", row, err)
	}
	// The second read is local.
	res, out = blob("GET", oldID)
	if res.StatusCode != 200 || out != string(old) || res.Header.Get(upstream.Header) != "" || java.gets.Load() != 1 ||
		res.Header.Get("Cache-Control") != cacheForever || res.Header.Get("Content-Type") != "image/png" {
		t.Errorf("the second read: %d upstream=%q GETs=%d", res.StatusCode, res.Header.Get(upstream.Header), java.gets.Load())
	}
	// Absent here and there.
	if res, out := blob("GET", strings.Repeat("d", 64)); res.StatusCode != 404 || out != `{"message":"No such blob in repository ci-baselines: `+strings.Repeat("d", 64)+`"}` {
		t.Errorf("absent everywhere: %d %s", res.StatusCode, out)
	}
	// A body that is not the blob it is named after, and one that ends
	// early: the transfer fails and nothing is stored.
	for name, id := range map[string]string{"other bytes": lyingID, "a short body": shortID} {
		req, _ := http.NewRequest("GET", env.URL+base+"ci-baselines/blobs/"+id, nil)
		req.Header.Set("Authorization", "Bearer "+agent)
		res, err := http.DefaultClient.Do(req)
		if err == nil {
			got, readErr := io.ReadAll(res.Body)
			res.Body.Close()
			if readErr == nil && len(got) == len(java.blobs[id]) {
				t.Errorf("%s: the client got a complete answer", name)
			}
		}
		time.Sleep(50 * time.Millisecond)
		if stored(id) {
			t.Errorf("%s: stored", name)
		}
	}
	if tmp, _ := os.ReadDir(filepath.Join(env.Data, ".tmp")); len(tmp) != 0 {
		t.Errorf("temp files left: %v", tmp)
	}
	// A repository of a protocol type never asks the Java service.
	if res, _ := env.Request(t, "GET", base+"docs/blobs/"+oldID, agent, ""); res.StatusCode != 404 {
		t.Errorf("a blob of a docs repository: %d", res.StatusCode)
	}

	// The list is the union: the Java records and the local uploads.
	mine, _ := uploadOK(t, env, "ci-baselines", "", with(baselineMeta, "qits.path", "new.woff2"), []byte("wOF2new"))
	records := listOf(t, env, "ci-baselines", "?latest=false&min-size=0")
	if len(records) != 3 || records[0].ID != mine || records[1].ID != oldID || records[2].ID != lyingID {
		t.Fatalf("the union: %+v", records)
	}
	if q := java.query.Load(); q != "" {
		t.Errorf("the Java list got the query %q: only meta. predicates go upstream", q)
	}
	// A Java record keeps its spelling and its access time; a blob that was
	// copied and read here shows the read.
	if records[1].Metadata["Git.Mixed"] != "kept" || records[1].AccessedAt == nil || *records[2].AccessedAt != accessed {
		t.Errorf("the Java records: %+v", records[1:])
	}
	if got := listOf(t, env, "ci-baselines", "?meta.qits.path=old.png&never-accessed=false"); len(got) != 1 || got[0].ID != oldID || java.query.Load() != "meta.qits.path=old.png" {
		t.Errorf("a filtered union: %+v (Java query %q)", got, java.query.Load())
	}
	if got := listOf(t, env, "ci-baselines", "?meta.Git.Mixed=kept"); len(got) != 0 {
		// The fake filters only on qits.path, so this is the local filter.
		if got[0].ID != oldID || len(got) != 1 {
			t.Errorf("a mixed-case key of a Java record: %+v", got)
		}
	} else {
		t.Error("a mixed-case key of a Java record does not match its own spelling")
	}
	if got := listOf(t, env, "ci-baselines", "?latest"); len(got) != 1 || got[0].ID != mine {
		t.Errorf("latest over the union: %+v", got)
	}
	// A repository the Java service does not have: the local list.
	if got := listOf(t, env, "ci-videos", ""); len(got) != 0 {
		t.Errorf("ci-videos: %+v", got)
	}
	// A CI run of this service may publish bytes the Java service holds.
	if id, _ := uploadOK(t, env, "ci-baselines", "image/png", baselineMeta, lying); id != sha(lying) {
		t.Errorf("an upload with the upstream on: %s", id)
	}

	// Import the Java records, for the day the Java service goes away.
	who := upstream.Caller{Authorization: "Bearer " + agent}
	if n, err := ImportRecords(context.Background(), env.Deps, who, "ci-baselines"); err != nil || n != 2 {
		t.Fatalf("ImportRecords: %d %v", n, err)
	}
	if n, err := ImportRecords(context.Background(), env.Deps, who, "ci-baselines"); err != nil || n != 0 {
		t.Errorf("ImportRecords again: %d %v", n, err)
	}
	if got := listOf(t, env, "ci-baselines", ""); len(got) != 4 {
		t.Errorf("the union after the import: %d records, want 4", len(got))
	}
	local, _ := List(context.Background(), env.Pool, "ci-baselines")
	if len(local) != 4 || local[2].Source != SourceUpstream || local[2].BlobID != oldID || local[2].Path == "" || local[3].Path != "" || local[3].AccessedAt == nil {
		t.Errorf("the local records after the import: %+v", local)
	}

	// The Java service is down: a list and a miss answer 502, a local blob still reads.
	java.down.Store(true)
	if res, out := env.Request(t, "GET", base+"ci-baselines/blobs", agent, ""); res.StatusCode != 502 || !strings.Contains(out, `"message"`) {
		t.Errorf("the list with the Java service down: %d %s", res.StatusCode, out)
	}
	if res, out := blob("GET", strings.Repeat("e", 64)); res.StatusCode != 502 || !strings.Contains(out, `"message"`) {
		t.Errorf("a miss with the Java service down: %d %s", res.StatusCode, out)
	}
	if res, _ := blob("GET", oldID); res.StatusCode != 200 {
		t.Errorf("a local blob with the Java service down: %d", res.StatusCode)
	}
	if res, out := post(t, env, "ci-baselines", env.Idp.CIRun(t), "", baselineMeta, strings.NewReader("wOF2down")); res.StatusCode != 201 {
		t.Errorf("an upload with the Java service down: %d %s", res.StatusCode, out)
	}
}

// With the upstream off, the list shows every local record, imported ones too.
func TestImportedRecordsWithoutUpstream(t *testing.T) {
	java := &javaStore{records: []recordJSON{{ID: strings.Repeat("a", 64), Repository: "ci-baselines", MediaType: "image/png", Size: 5,
		CreatedAt: "2026-11-01T10:00:00Z", Metadata: map[string]string{"qits.path": "old.png"}}}}
	env := start(t, java, nil)
	who := upstream.Caller{Authorization: "Bearer " + env.Idp.Agent(t)}
	if n, err := ImportRecords(context.Background(), env.Deps, who, "ci-baselines"); err != nil || n != 1 {
		t.Fatalf("ImportRecords: %d %v", n, err)
	}
	env.Deps.Upstream = nil // the Java service is switched off
	got := listOf(t, env, "ci-baselines", "")
	if len(got) != 1 || got[0].ID != strings.Repeat("a", 64) || got[0].CreatedAt != "2026-11-01T10:00:00Z" || got[0].Metadata["qits.path"] != "old.png" {
		t.Errorf("the list after the switch-off: %+v", got)
	}
	if n, _, _ := Count(context.Background(), env.Pool, "ci-baselines"); n != 1 {
		t.Errorf("Count: %d", n)
	}
}
