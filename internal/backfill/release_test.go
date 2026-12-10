package backfill

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

// fakeJava answers the census and the forget of the Java service as the
// contract of qits-3560 says. It pages its items a few at a time, so a
// test sees the cursor work.
type fakeJava struct {
	mu sync.Mutex
	// census are the items by type.
	census map[string][]censusItem
	// pageSize is how many items one page holds.
	pageSize int
	// unknown and failed name items the forget answers so; silent items
	// it leaves out of its answer.
	unknown, failed, silent map[string]bool
	// forgetStatus, when not 0, is the status of every forget call.
	forgetStatus int
	// censusStatus, when not 0, is the status of every census call.
	censusStatus int
	// hold, when set, blocks each census call until it is closed; entered
	// gets one value per blocked call.
	hold    chan struct{}
	entered chan struct{}

	batches    [][]forgetItem
	censusAsks []string
	bearers    []string
}

func newFakeJava() *fakeJava {
	return &fakeJava{census: map[string][]censusItem{}, pageSize: 3,
		unknown: map[string]bool{}, failed: map[string]bool{}, silent: map[string]bool{}}
}

func itemKey(typ, repository, identity string) string { return typ + " " + repository + " " + identity }

func (f *fakeJava) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.bearers = append(f.bearers, r.Header.Get("Authorization"))
	f.mu.Unlock()
	switch {
	case r.Method == "GET" && r.URL.Path == censusPath:
		f.serveCensus(w, r)
	case r.Method == "POST" && r.URL.Path == forgetPath:
		f.serveForget(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeJava) serveCensus(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	hold, entered := f.hold, f.entered
	f.censusAsks = append(f.censusAsks, r.URL.RawQuery)
	status := f.censusStatus
	f.mu.Unlock()
	if hold != nil {
		entered <- struct{}{}
		select {
		case <-hold:
		case <-r.Context().Done():
			return
		}
	}
	if status != 0 {
		http.Error(w, "census broken", status)
		return
	}
	q := r.URL.Query()
	if q.Get("limit") != "500" {
		http.Error(w, "limit must be 500 here", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	items := f.census[q.Get("type")]
	f.mu.Unlock()
	from := 0
	if c := q.Get("cursor"); c != "" {
		from, _ = strconv.Atoi(strings.TrimPrefix(c, "at-"))
	}
	to := min(from+f.pageSize, len(items))
	page := censusPageJSON{Items: append([]censusItem{}, items[from:to]...)}
	if to < len(items) {
		next := "at-" + strconv.Itoa(to)
		page.NextCursor = &next
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(page)
}

func (f *fakeJava) serveForget(w http.ResponseWriter, r *http.Request) {
	var req forgetRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || r.Header.Get("Content-Type") != "application/json" {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.batches = append(f.batches, req.Items)
	if len(req.Items) > forgetBatch {
		http.Error(w, "too many items", http.StatusBadRequest)
		return
	}
	if f.forgetStatus != 0 {
		http.Error(w, "forget broken", f.forgetStatus)
		return
	}
	answer := map[string]any{"forgotten": []forgetItem{}, "unknown": []forgetItem{}, "failed": []any{}}
	var forgotten, unknown []forgetItem
	var failed []any
	for _, it := range req.Items {
		k := itemKey(it.Type, it.Repository, it.Identity)
		switch {
		case f.silent[k]:
		case f.unknown[k]:
			unknown = append(unknown, it)
		case f.failed[k]:
			failed = append(failed, map[string]any{"item": it, "error": "disk said no"})
		default:
			forgotten = append(forgotten, it)
		}
	}
	if forgotten != nil {
		answer["forgotten"] = forgotten
	}
	if unknown != nil {
		answer["unknown"] = unknown
	}
	if failed != nil {
		answer["failed"] = failed
	}
	answer["blobsUnlinked"] = len(forgotten)
	answer["bytesUnlinked"] = 100 * len(forgotten)
	answer["disk"] = map[string]any{"freeBytes": 4242}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(answer)
}

// set changes the fake while it may serve.
func (f *fakeJava) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

func (f *fakeJava) add(it censusItem) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.census[it.Type] = append(f.census[it.Type], it)
}

// forgotten are the items of every forget call, as "type repository identity".
func (f *fakeJava) forgotten() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, b := range f.batches {
		for _, it := range b {
			out = append(out, itemKey(it.Type, it.Repository, it.Identity))
		}
	}
	sort.Strings(out)
	return out
}

func (f *fakeJava) batchSizes() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []int
	for _, b := range f.batches {
		out = append(out, len(b))
	}
	return out
}

// releaseStore starts the new service with f as the Java service.
func releaseStore(t *testing.T, f *fakeJava) (*testkit.Env, *worker) {
	env := testkit.Start(t, testkit.Options{Families: families(), Java: f})
	return env, workerOf(env.Deps)
}

// heldItem is the census item of an identity this store holds, with the
// blobs it holds here: what a census lists when the copy is whole.
func heldItem(t *testing.T, w *worker, typ repositories.Type, repository, identity string) censusItem {
	t.Helper()
	held, err := w.holdings(context.Background(), typ)
	if err != nil {
		t.Fatal(err)
	}
	c, ok := held[keyOf(typ, repository, identity)]
	if !ok {
		var names []string
		for k := range held {
			names = append(names, k.Repository+" "+k.Identity)
		}
		sort.Strings(names)
		t.Fatalf("%s %s %s is not held here; held: %v", typ.Wire(), repository, identity, names)
	}
	return censusItem{Type: typ.Wire(), Repository: repository, Identity: identity, Blobs: blobsOfHeld(t, w, c)}
}

func blobsOfHeld(t *testing.T, w *worker, c engine.Candidate) []censusBlob {
	t.Helper()
	var out []censusBlob
	for _, b := range c.Blobs {
		path, err := blobPath(b)
		if err != nil {
			t.Fatal(err)
		}
		info, err := w.d.Volume.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, censusBlob{Digest: "sha256:" + b.ID, Size: info.Size})
	}
	return out
}

func sha(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func runRelease(t *testing.T, env *testkit.Env, query string, want int) (ReleaseReport, string) {
	t.Helper()
	res, body := env.Request(t, "POST", releasePath+query, env.Idp.System(t), "")
	if res.StatusCode != want {
		t.Fatalf("POST %s%s: %d %s, want %d", releasePath, query, res.StatusCode, body, want)
	}
	if want != 200 {
		return ReleaseReport{}, body
	}
	return decode[ReleaseReport](t, body), body
}

func lineOf(t *testing.T, r ReleaseReport, typ string) ReleaseType {
	t.Helper()
	for _, l := range r.Types {
		if l.Type == typ {
			return l
		}
	}
	t.Fatalf("no line for %s in %+v", typ, r.Types)
	return ReleaseType{}
}

// The census names each type's identities as the Java GC plan does. Each
// spelling below is held here, so every item is verified and forgotten.
func TestReleaseMapsEveryTypeOntoThisStore(t *testing.T) {
	f := newFakeJava()
	env, w := releaseStore(t, f)
	p := publisherOf(t, env)
	p.generation(1)
	p.baseline("kept")
	baselineID := column(t, env, `select blob_id from blobs_record where repository = 'ci-baselines'`)
	if baselineID == "" {
		t.Fatal("no baseline record")
	}

	spellings := []struct {
		t                    repositories.Type
		repository, identity string
	}{
		{repositories.OCIImages, "qits", "app:2026.1.1"},
		{repositories.MavenPackages, "maven", "eu.wohlben.qits:lib:2026.1.1"},
		{repositories.NPMPackages, "npm", "pkg@2026.1.1"},
		{repositories.GoModules, "go", goLib + "@v0.1.0"},
		{repositories.Docs, "docs", "site@2026.1.1"},
		{repositories.DaemonBinaries, "daemons", "ci-daemon@2026.1.1"},
		{repositories.SBOMs, "sboms", "npm/pkg@2026.1.1"},
		{repositories.CIBaselines, "ci-baselines", "sha256:" + baselineID},
	}
	var want []string
	for _, s := range spellings {
		it := heldItem(t, w, s.t, s.repository, s.identity)
		f.add(it)
		want = append(want, itemKey(s.t.Wire(), s.repository, s.identity))
	}

	// The blobs are the bytes that were published, not only what the
	// lookup says: the daemon's binary and the image's layer.
	digests := func(it censusItem) string {
		var out []string
		for _, b := range it.Blobs {
			out = append(out, b.Digest)
		}
		return strings.Join(out, " ")
	}
	if d := digests(heldItem(t, w, repositories.DaemonBinaries, "daemons", "ci-daemon@2026.1.1")); d != sha("binary of ci-daemon 2026.1.1") {
		t.Errorf("the daemon holds %s", d)
	}
	if d := digests(heldItem(t, w, repositories.OCIImages, "qits", "app:2026.1.1")); !strings.Contains(d, sha("layer of app:2026.1.1")) || len(strings.Fields(d)) != 3 {
		t.Errorf("the tag holds %s; want its manifest, config and layer", d)
	}

	// Java keeps the checksum files of a maven file as blobs; here they are
	// built on each read. The sha1 text of the jar is whole here.
	jar := sha1.Sum([]byte("jar of lib 2026.1.1"))
	text := hex.EncodeToString(jar[:])
	f.mu.Lock()
	m := &f.census[repositories.MavenPackages.Wire()][0]
	m.Blobs = append(m.Blobs, censusBlob{Digest: sha(text), Size: int64(len(text))})
	f.mu.Unlock()

	got, _ := runRelease(t, env, "?dryRun=false", 200)
	if got.DryRun || got.Census != 8 || got.Verified != 8 || got.Forgotten != 8 || got.NotCopied != 0 || got.Incomplete != 0 || got.Failed != 0 {
		t.Fatalf("report: %+v", got.ReleaseFigures)
	}
	for _, l := range got.Types {
		if l.Error != nil || l.Forgotten != 1 {
			t.Errorf("%s: %+v error %v, incomplete %v", l.Type, l.ReleaseFigures, l.Error, l.IncompleteItems)
		}
	}
	sort.Strings(want)
	if fg := f.forgotten(); strings.Join(fg, "\n") != strings.Join(want, "\n") {
		t.Fatalf("forgotten:\n%s\nwant:\n%s", strings.Join(fg, "\n"), strings.Join(want, "\n"))
	}
	if got.BlobsUnlinked != 8 || got.BytesUnlinked != 800 || string(got.Disk) != `{"freeBytes":4242}` {
		t.Errorf("sums: %d blobs, %d bytes, disk %s", got.BlobsUnlinked, got.BytesUnlinked, got.Disk)
	}
	for _, b := range f.bearers {
		if !strings.HasPrefix(b, "Bearer ") || len(b) < 20 {
			t.Fatalf("a call to Java came without the service's bearer: %q", b)
		}
	}
}

// Only an item whose every blob is here with its digest and size goes to
// the forget.
func TestReleaseForgetsOnlyWholeCopies(t *testing.T) {
	f := newFakeJava()
	env, w := releaseStore(t, f)
	p := publisherOf(t, env)
	for n := 1; n <= 4; n++ {
		v := fmt.Sprintf("2026.1.%d", n)
		p.put("PUT", "/artifacts/daemons/ci-daemon/"+v, []byte("binary of ci-daemon "+v), "application/octet-stream")
	}
	daemon := func(v string) censusItem {
		return heldItem(t, w, repositories.DaemonBinaries, "daemons", "ci-daemon@"+v)
	}
	whole := daemon("2026.1.1")
	wrongSize := daemon("2026.1.2")
	wrongSize.Blobs[0].Size++
	extraBlob := daemon("2026.1.3")
	extraBlob.Blobs = append(extraBlob.Blobs, censusBlob{Digest: sha("not here"), Size: 8})
	fileGone := daemon("2026.1.4")
	absent := censusItem{Type: "daemon-binaries", Repository: "daemons", Identity: "ci-daemon@2026.9.9", Blobs: []censusBlob{{Digest: sha("x"), Size: 1}}}
	noBlobs := censusItem{Type: "daemon-binaries", Repository: "daemons", Identity: "ci-daemon@2026.1.1"}
	badDigest := daemon("2026.1.1")
	badDigest.Blobs[0].Digest = "md5:abc"
	for _, it := range []censusItem{whole, wrongSize, extraBlob, fileGone, absent, noBlobs, badDigest} {
		f.add(it)
	}
	// The file of 2026.1.4 leaves the volume after the census was built.
	held, _ := w.holdings(context.Background(), repositories.DaemonBinaries)
	path, _ := blobPath(held[engine.Key{Repository: "daemons", Identity: "ci-daemon@2026.1.4"}].Blobs[0])
	if err := os.Remove(filepath.Join(env.Data, path)); err != nil {
		t.Fatal(err)
	}

	got, _ := runRelease(t, env, "?type=daemon-binaries&dryRun=false", 200)
	if len(got.Types) != 1 {
		t.Fatalf("types: %+v", got.Types)
	}
	l := got.Types[0]
	if l.Census != 7 || l.Verified != 1 || l.Forgotten != 1 || l.NotCopied != 1 || l.Incomplete != 5 {
		t.Fatalf("line: %+v, incomplete %+v", l.ReleaseFigures, l.IncompleteItems)
	}
	if fg := f.forgotten(); len(fg) != 1 || fg[0] != itemKey("daemon-binaries", "daemons", "ci-daemon@2026.1.1") {
		t.Fatalf("forgotten: %v", fg)
	}
	if len(l.NotCopiedItems) != 1 || l.NotCopiedItems[0].Identity != "ci-daemon@2026.9.9" {
		t.Errorf("not copied: %+v", l.NotCopiedItems)
	}
	reasons := map[string]string{}
	for _, it := range l.IncompleteItems {
		reasons[it.Identity] += it.Reason + ";"
	}
	for identity, want := range map[string]string{
		"ci-daemon@2026.1.2": "bytes, the census says",
		"ci-daemon@2026.1.3": "is not here",
		"ci-daemon@2026.1.4": "is not on the volume",
		"ci-daemon@2026.1.1": "lists no blobs",
	} {
		if !strings.Contains(reasons[identity], want) {
			t.Errorf("%s: reason %q, want %q", identity, reasons[identity], want)
		}
	}
	if !strings.Contains(reasons["ci-daemon@2026.1.1"], "not a sha256 digest") {
		t.Errorf("the md5 digest: %q", reasons["ci-daemon@2026.1.1"])
	}
}

// A dry run checks everything and sends nothing.
func TestReleaseDryRunSendsNothing(t *testing.T) {
	f := newFakeJava()
	env, w := releaseStore(t, f)
	publisherOf(t, env).put("PUT", "/artifacts/daemons/ci-daemon/2026.1.1", []byte("binary"), "application/octet-stream")
	f.add(heldItem(t, w, repositories.DaemonBinaries, "daemons", "ci-daemon@2026.1.1"))

	for _, query := range []string{"", "?dryRun=true"} {
		got, _ := runRelease(t, env, query, 200)
		if !got.DryRun || got.Verified != 1 || got.Forgotten != 0 || len(got.Types) != len(releaseTypes) {
			t.Fatalf("%q: %+v", query, got)
		}
	}
	if n := len(f.batchSizes()); n != 0 {
		t.Fatalf("a dry run sent %d forget calls", n)
	}
}

// The census is read page by page, and the forget gets at most 200 items
// a call.
func TestReleasePagesTheCensusAndBatchesTheForget(t *testing.T) {
	f := newFakeJava()
	f.pageSize = 7
	env, w := releaseStore(t, f)
	p := publisherOf(t, env)
	const n = 201
	for i := range n {
		p.baseline(fmt.Sprintf("baseline %d", i))
	}
	held, err := w.holdings(context.Background(), repositories.CIBaselines)
	if err != nil || len(held) != n {
		t.Fatalf("%d baselines held, %v", len(held), err)
	}
	for _, c := range held {
		f.add(censusItem{Type: "ci-baselines", Repository: c.Repository, Identity: c.Identity, Blobs: blobsOfHeld(t, w, c)})
	}

	got, _ := runRelease(t, env, "?type=ci-baselines&dryRun=false", 200)
	if got.Census != n || got.Verified != n || got.Forgotten != n {
		t.Fatalf("report: %+v", got.ReleaseFigures)
	}
	if sizes := f.batchSizes(); len(sizes) != 2 || sizes[0] != 200 || sizes[1] != 1 {
		t.Fatalf("batches: %v", sizes)
	}
	pages := (n + f.pageSize - 1) / f.pageSize
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.censusAsks) != pages {
		t.Fatalf("%d census calls, want %d: %v", len(f.censusAsks), pages, f.censusAsks)
	}
	if f.censusAsks[0] != "type=ci-baselines&limit=500" || f.censusAsks[1] != "type=ci-baselines&limit=500&cursor=at-7" {
		t.Errorf("census queries: %v", f.censusAsks[:2])
	}
}

// What the forget answers is counted; a failed call stops the type and
// counts its batch as failed; a failed census stops the type.
func TestReleaseCountsUnknownAndFailed(t *testing.T) {
	f := newFakeJava()
	env, w := releaseStore(t, f)
	p := publisherOf(t, env)
	for n := 1; n <= 4; n++ {
		v := fmt.Sprintf("2026.1.%d", n)
		p.put("PUT", "/artifacts/daemons/ci-daemon/"+v, []byte("binary "+v), "application/octet-stream")
		f.add(heldItem(t, w, repositories.DaemonBinaries, "daemons", "ci-daemon@"+v))
	}
	f.set(func() {
		f.unknown[itemKey("daemon-binaries", "daemons", "ci-daemon@2026.1.2")] = true
		f.failed[itemKey("daemon-binaries", "daemons", "ci-daemon@2026.1.3")] = true
		f.silent[itemKey("daemon-binaries", "daemons", "ci-daemon@2026.1.4")] = true
	})

	got, _ := runRelease(t, env, "?type=daemon-binaries&dryRun=false", 200)
	l := got.Types[0]
	if l.Error != nil || l.Verified != 4 || l.Forgotten != 1 || l.Unknown != 1 || l.Failed != 2 {
		t.Fatalf("line: %+v error %v", l.ReleaseFigures, l.Error)
	}
	if len(l.UnknownItems) != 1 || l.UnknownItems[0].Identity != "ci-daemon@2026.1.2" {
		t.Errorf("unknown: %+v", l.UnknownItems)
	}
	failed := map[string]string{}
	for _, it := range l.FailedItems {
		failed[it.Identity] = it.Reason
	}
	if failed["ci-daemon@2026.1.3"] != "disk said no" || failed["ci-daemon@2026.1.4"] != "the forget answer does not name it" {
		t.Errorf("failed: %+v", l.FailedItems)
	}

	// The forget fails as a whole.
	f.set(func() { f.forgetStatus = http.StatusInternalServerError })
	got, _ = runRelease(t, env, "?type=daemon-binaries&dryRun=false", 200)
	l = got.Types[0]
	if l.Error == nil || !strings.Contains(*l.Error, "the Java forget") || l.Failed != 4 || l.Forgotten != 0 {
		t.Fatalf("forget broken: %+v error %v", l.ReleaseFigures, l.Error)
	}

	// The census fails: the type stops and the next one runs.
	f.set(func() { f.forgetStatus, f.censusStatus = 0, http.StatusInternalServerError })
	got, _ = runRelease(t, env, "?type=daemon-binaries&type=docs&dryRun=false", 200)
	if len(got.Types) != 2 {
		t.Fatalf("types: %+v", got.Types)
	}
	for _, l := range got.Types {
		if l.Error == nil || !strings.Contains(*l.Error, "the Java census") {
			t.Errorf("%s: error %v", l.Type, l.Error)
		}
	}
}

// One release at a time; a second answers 409. A release whose request
// ends stops, sends nothing more and frees the lock.
func TestReleaseRunsOnceAtATime(t *testing.T) {
	f := newFakeJava()
	env, w := releaseStore(t, f)
	publisherOf(t, env).put("PUT", "/artifacts/daemons/ci-daemon/2026.1.1", []byte("binary"), "application/octet-stream")
	f.add(heldItem(t, w, repositories.DaemonBinaries, "daemons", "ci-daemon@2026.1.1"))
	f.set(func() { f.hold, f.entered = make(chan struct{}), make(chan struct{}, 8) })

	type result struct {
		status int
		body   string
	}
	first := make(chan result, 1)
	go func() {
		res, body := env.Request(t, "POST", releasePath+"?type=daemon-binaries&dryRun=false", env.Idp.System(t), "")
		first <- result{res.StatusCode, body}
	}()
	<-f.entered
	_, body := runRelease(t, env, "?type=daemon-binaries", http.StatusConflict)
	if !strings.Contains(body, "runs already") {
		t.Errorf("409 body: %s", body)
	}
	close(f.hold)
	if r := <-first; r.status != 200 {
		t.Fatalf("the first release: %d %s", r.status, r.body)
	}

	// The request ends while the census is asked.
	f.set(func() { f.hold, f.batches = make(chan struct{}), nil })
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "POST", env.URL+releasePath+"?type=daemon-binaries&dryRun=false", nil)
	req.Header.Set("Authorization", "Bearer "+env.Idp.System(t))
	done := make(chan error, 1)
	go func() {
		res, err := http.DefaultClient.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, res.Body)
			res.Body.Close()
		}
		done <- err
	}()
	<-f.entered
	cancel()
	<-done
	f.set(func() { f.hold = nil })
	// The lock is free again once the handler returned.
	deadline := time.Now().Add(10 * time.Second)
	for {
		res, body := env.Request(t, "POST", releasePath+"?type=daemon-binaries", env.Idp.System(t), "")
		if res.StatusCode == 200 {
			break
		}
		if res.StatusCode != http.StatusConflict || time.Now().After(deadline) {
			t.Fatalf("after the cancelled release: %d %s", res.StatusCode, body)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if n := len(f.batchSizes()); n != 0 {
		t.Fatalf("the cancelled release sent %d forget calls", n)
	}
}

func TestReleaseRefusals(t *testing.T) {
	f := newFakeJava()
	env, _ := releaseStore(t, f)
	runRelease(t, env, "?type=oci", http.StatusBadRequest)
	runRelease(t, env, "?dryRun=maybe", http.StatusBadRequest)
	if res, body := env.Request(t, "POST", releasePath, env.Idp.Agent(t), ""); res.StatusCode != http.StatusForbidden {
		t.Errorf("an agent: %d %s", res.StatusCode, body)
	}

	alone := testkit.Start(t, testkit.Options{Families: families()})
	if res, body := alone.Request(t, "POST", releasePath, alone.Idp.System(t), ""); res.StatusCode != http.StatusConflict || !strings.Contains(body, "upstream is off") {
		t.Errorf("upstream off: %d %s", res.StatusCode, body)
	}
}
