package explorer_test

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
)

// java is a fake Java service: canned answers by escaped path. Any other
// path is 404, so a publish here finds nothing there.
type java struct {
	mu      sync.Mutex
	answers map[string]string // path -> body (JSON for the explorer, bytes for a wire file)
	status  int               // when set, every explorer path answers this
	broken  bool              // every explorer path answers a cut body
	seen    []string          // "<path>?<query> <authorization>" of the explorer reads
}

func (j *java) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	j.mu.Lock()
	defer j.mu.Unlock()
	path := r.URL.EscapedPath()
	explorer := strings.HasPrefix(path, "/artifacts/api/")
	if explorer {
		j.seen = append(j.seen, path+"?"+r.URL.RawQuery+" "+r.Header.Get("Authorization"))
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		switch {
		case j.broken:
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"images":[{"name":`))
			return
		case j.status != 0:
			w.WriteHeader(j.status)
			return
		}
	}
	body, ok := j.answers[path]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if explorer || strings.HasPrefix(path, "/artifacts/docs/") {
		w.Header().Set("Content-Type", "application/json")
	} else {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Docker-Content-Digest", "sha256:"+sha([]byte(body)))
	}
	w.Header().Set("Content-Length", fmt.Sprint(len(body)))
	if r.Method != http.MethodHead {
		w.Write([]byte(body))
	}
}

func (j *java) set(path, body string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.answers[path] = body
}

// With the Java service as the upstream, every list is the union of what is
// here and what is only there.
func TestUnion(t *testing.T) {
	old := buildImage(`{"n":1}`, "java layer")   // the Java service has it under 1.0 and latest
	fresh := buildImage(`{"n":2}`, "java layer") // pushed here under 2.0; latest moved to it here
	daemon10 := "daemon one-oh"
	pom10 := "<project>1.0</project>"

	j := &java{answers: map[string]string{
		api + "qits/images": `{"images":[{"name":"legacy","tagCount":5,"manifestCount":4,"sizeBytes":4000},{"name":"team/app","tagCount":2,"manifestCount":1,"sizeBytes":1000}]}`,
		api + "qits/images/team/app/tags": fmt.Sprintf(`{"tags":[`+
			`{"tag":"1.0","digest":"%s","sizeBytes":1000,"createdAt":"2026-01-01T00:00:00Z","accessedAt":null},`+
			`{"tag":"latest","digest":"%s","sizeBytes":1000,"createdAt":"2026-01-02T00:00:00Z","accessedAt":"2026-01-03T00:00:00Z"}]}`, old.digest(), old.digest()),
		api + "qits/images/team/app/manifests": fmt.Sprintf(`{"manifests":[`+
			`{"digest":"%s","mediaType":"%s","sizeBytes":1000,"createdAt":"2026-01-01T00:00:00Z","accessedAt":"2026-01-03T00:00:00Z","tags":["1.0","latest"]}]}`, old.digest(), manifestType),

		api + "npm/packages": `{"packages":[{"name":"left-pad","versionCount":2,"latest":"1.0.0"},{"name":"old-only","versionCount":1,"latest":null}]}`,
		api + "npm/packages/left-pad/versions": `{"versions":[` +
			`{"version":"0.9.0","tarballSizeBytes":90,"publishedAt":"2026-01-01T00:00:00Z","accessedAt":null,"distTags":["old"]},` +
			`{"version":"1.0.0","tarballSizeBytes":null,"publishedAt":"2026-01-02T00:00:00.5Z","accessedAt":null,"distTags":["latest"]}]}`,

		api + "maven/maven-packages": `{"packages":[{"name":"eu.x:lib","versionCount":1,"sizeBytes":100},{"name":"old:only","versionCount":7,"sizeBytes":700}]}`,
		api + "maven/maven-packages/eu.x:lib/versions": `{"versions":[` +
			`{"version":"1.0","files":["lib-1.0.jar","lib-1.0.pom"],"sizeBytes":100,"publishedAt":"2026-01-01T00:00:00Z"}]}`,
		"/artifacts/maven/maven/eu/x/lib/1.0/lib-1.0.pom": pom10,

		api + "daemons/daemons": `{"daemons":[{"name":"old-daemon","versionCount":1,"latestVersion":"0.1","latestPublishedAt":"2026-01-01T00:00:00Z","sizeBytes":10},` +
			`{"name":"qits-ci-daemon","versionCount":2,"latestVersion":"1.1","latestPublishedAt":"2026-01-02T00:00:00Z","sizeBytes":30}]}`,
		api + "daemons/daemons/qits-ci-daemon/versions": fmt.Sprintf(`{"versions":[`+
			`{"version":"1.1","digest":"sha256:%s","sizeBytes":17,"publishedAt":"2026-01-02T00:00:00Z","accessedAt":null},`+
			`{"version":"1.0","digest":"sha256:%s","sizeBytes":%d,"publishedAt":"2026-01-01T00:00:00Z","accessedAt":"2026-01-05T00:00:00Z"}]}`,
			strings.Repeat("b", 64), sha([]byte(daemon10)), len(daemon10)),
		"/artifacts/daemons/qits-ci-daemon/1.0": daemon10,

		api + "docs/docs": `{"sites":[{"name":"@routes/app","versionCount":2,"latestVersion":"2","latestPublishedAt":"2026-01-02T00:00:00Z","sizeBytes":50},` +
			`{"name":"java-only","versionCount":1,"latestVersion":"9","latestPublishedAt":"2026-01-01T00:00:00Z","sizeBytes":9}]}`,
		api + "docs/docs/@routes/app/versions": `{"versions":[` +
			`{"version":"2","fileCount":2,"sizeBytes":30,"publishedAt":"2026-01-02T00:00:00Z","accessedAt":null,"metadata":{"git.branch.name":"main"}},` +
			`{"version":"1","fileCount":1,"sizeBytes":20,"publishedAt":"2026-01-01T00:00:00Z","accessedAt":null,"metadata":{}}]}`,
		// The docs wire's description of version 2: reading it here makes
		// local rows for it, with no file bytes yet.
		"/artifacts/docs/docs/@routes/app/-/2": `{"name":"@routes/app","version":"2","fileCount":2,"totalBytes":30,"publishedAt":"2026-01-02T00:00:00Z","metadata":{"git.branch.name":"main"},"files":["a.txt","index.html"]}`,

		"/artifacts/api/store/summary": `{"ociPerImageSumBytes":1,"ociUnionBytes":2,"ociMirrorBytes":0,"orphanBytes":3,"npmPublishedBytes":4,"npmProxyTarballBytes":0,` +
			`"npmProxyPackumentBytes":0,"mavenPublishedBytes":5,"mavenProxyBytes":0,"daemonBinaryBytes":6,"docsBytes":7,"sbomBytes":8,"goModuleBytes":9,"diskTotalBytes":1000}`,
	}}
	env := start(t, j)
	agent := env.Idp.Agent(t)

	// Published here.
	push(t, env, "team/app", "2.0", fresh)
	push(t, env, "team/app", "latest", fresh)
	push(t, env, "only-here", "v1", fresh)
	newer := publishNpm(t, env, "left-pad", "1.1.0", "latest")
	here := publishNpm(t, env, "new-here", "0.0.1", "latest")
	pom20 := "<project>2.0</project>"
	publishMaven(t, env, "eu/x/lib/2.0/lib-2.0.pom", pom20)
	publishMaven(t, env, "new/group/thing/1/thing-1.pom", "<thing/>")
	publishDaemon(t, env, "qits-ci-daemon", "2.0", "daemon two-oh")
	publishDaemon(t, env, "new-daemon", "1", "new")
	publishDocs(t, env, "@routes/app", "3", map[string]string{"index.html": "three"}, map[string]string{"git.branch.name": "main"})
	publishDocs(t, env, "only-here", "1", map[string]string{"index.html": "x"}, nil)

	// Copied from the Java service by a read through the wire routes.
	for _, path := range []string{"/artifacts/maven/maven/eu/x/lib/1.0/lib-1.0.pom", "/artifacts/daemons/qits-ci-daemon/1.0", "/artifacts/docs/docs/@routes/app/-/2"} {
		if res, body := env.Request(t, "GET", path, agent, ""); res.StatusCode != 200 {
			t.Fatalf("copying %s: %d %s", path, res.StatusCode, body)
		}
	}
	eventually(t, "the copy of the daemon", func() bool {
		res, _ := env.Request(t, "HEAD", "/artifacts/daemons/qits-ci-daemon/1.0", agent, "")
		return res.StatusCode == 200 && res.Header.Get("X-Qits-Upstream") == ""
	})

	// Images. team/app is in both: the Java figures plus what was pushed
	// here (a tag that both have counts twice; union.go says so).
	want(t, env, api+"qits/images", fmt.Sprintf(`{"images":[`+
		`{"name":"legacy","tagCount":5,"manifestCount":4,"sizeBytes":4000},`+
		`{"name":"only-here","tagCount":1,"manifestCount":1,"sizeBytes":%d},`+
		`{"name":"team/app","tagCount":4,"manifestCount":2,"sizeBytes":%d}]}`, fresh.size(), 1000+fresh.size()))
	// latest was moved here: the local row. 1.0 is only there.
	want(t, env, api+"qits/images/team/app/tags", fmt.Sprintf(`{"tags":[`+
		`{"tag":"1.0","digest":"%s","sizeBytes":1000,"createdAt":"T","accessedAt":null},`+
		`{"tag":"2.0","digest":"%s","sizeBytes":%d,"createdAt":"T","accessedAt":null},`+
		`{"tag":"latest","digest":"%s","sizeBytes":%d,"createdAt":"T","accessedAt":null}]}`,
		old.digest(), fresh.digest(), fresh.size(), fresh.digest(), fresh.size()))
	// The Java manifest loses the tag that moved.
	lines := []string{
		fmt.Sprintf(`{"digest":"%s","mediaType":"%s","sizeBytes":1000,"createdAt":"T","accessedAt":"T","tags":["1.0"]}`, old.digest(), manifestType),
		fmt.Sprintf(`{"digest":"%s","mediaType":"%s","sizeBytes":%d,"createdAt":"T","accessedAt":null,"tags":["2.0","latest"]}`, fresh.digest(), manifestType, fresh.size()),
	}
	sort.Strings(lines)
	want(t, env, api+"qits/images/team/app/manifests", `{"manifests":[`+strings.Join(lines, ",")+`]}`)
	// The filter is applied here, after the merge, and is not sent on.
	want(t, env, api+"qits/images/team/app/tags?min-size=1001", `{"tags":[]}`)
	want(t, env, api+"qits/images/team/app/tags?min-size=1000&max-size=1000", fmt.Sprintf(
		`{"tags":[{"tag":"1.0","digest":"%s","sizeBytes":1000,"createdAt":"T","accessedAt":null}]}`, old.digest()))
	want(t, env, api+"qits/images/team/app/manifests?never-accessed=false", `{"manifests":[`+lines[indexOf(lines, old.digest())]+`]}`)
	// An image the Java service does not list: its answer for the image is
	// an empty list, and the local rows are the answer.
	j.set(api+"qits/images/only-here/tags", `{"tags":[]}`)
	want(t, env, api+"qits/images/only-here/tags", fmt.Sprintf(
		`{"tags":[{"tag":"v1","digest":"%s","sizeBytes":%d,"createdAt":"T","accessedAt":null}]}`, fresh.digest(), fresh.size()))

	// npm. latest moved here to 1.1.0.
	want(t, env, api+"npm/packages", `{"packages":[`+
		`{"name":"left-pad","versionCount":3,"latest":"1.1.0"},{"name":"new-here","versionCount":1,"latest":"0.0.1"},{"name":"old-only","versionCount":1,"latest":null}]}`)
	want(t, env, api+"npm/packages/left-pad/versions", fmt.Sprintf(`{"versions":[`+
		`{"version":"0.9.0","tarballSizeBytes":90,"publishedAt":"T","accessedAt":null,"distTags":["old"]},`+
		`{"version":"1.0.0","tarballSizeBytes":null,"publishedAt":"T","accessedAt":null,"distTags":[]},`+
		`{"version":"1.1.0","tarballSizeBytes":%d,"publishedAt":"T","accessedAt":null,"distTags":["latest"]}]}`, len(newer)))
	// The Java service has no such package: 404 there for the package
	// would be an empty list; here it lists nothing for it.
	j.set(api+"npm/packages/new-here/versions", `{"versions":[]}`)
	want(t, env, api+"npm/packages/new-here/versions", fmt.Sprintf(
		`{"versions":[{"version":"0.0.1","tarballSizeBytes":%d,"publishedAt":"T","accessedAt":null,"distTags":["latest"]}]}`, len(here)))

	// Maven. The copied pom of 1.0 is in the Java figures already.
	want(t, env, api+"maven/maven-packages", fmt.Sprintf(`{"packages":[`+
		`{"name":"eu.x:lib","versionCount":2,"sizeBytes":%d},{"name":"new.group:thing","versionCount":1,"sizeBytes":8},{"name":"old:only","versionCount":7,"sizeBytes":700}]}`, 100+len(pom20)))
	want(t, env, api+"maven/maven-packages/eu.x:lib/versions", fmt.Sprintf(`{"versions":[`+
		`{"version":"1.0","files":["lib-1.0.jar","lib-1.0.pom"],"sizeBytes":100,"publishedAt":"T"},`+
		`{"version":"2.0","files":["lib-2.0.pom"],"sizeBytes":%d,"publishedAt":"T"}]}`, len(pom20)))

	// Daemons. 1.0 was copied: it does not count again.
	want(t, env, api+"daemons/daemons", fmt.Sprintf(`{"daemons":[`+
		`{"name":"new-daemon","versionCount":1,"latestVersion":"1","latestPublishedAt":"T","sizeBytes":3},`+
		`{"name":"old-daemon","versionCount":1,"latestVersion":"0.1","latestPublishedAt":"T","sizeBytes":10},`+
		`{"name":"qits-ci-daemon","versionCount":3,"latestVersion":"2.0","latestPublishedAt":"T","sizeBytes":%d}]}`, 30+len("daemon two-oh")))
	want(t, env, api+"daemons/daemons/qits-ci-daemon/versions", fmt.Sprintf(`{"versions":[`+
		`{"version":"2.0","digest":"sha256:%s","sizeBytes":%d,"publishedAt":"T","accessedAt":null},`+
		`{"version":"1.1","digest":"sha256:%s","sizeBytes":17,"publishedAt":"T","accessedAt":null},`+
		`{"version":"1.0","digest":"sha256:%s","sizeBytes":%d,"publishedAt":"T","accessedAt":"T"}]}`,
		sha([]byte("daemon two-oh")), len("daemon two-oh"), strings.Repeat("b", 64), sha([]byte(daemon10)), len(daemon10)))

	// Docs. Version 2 is known here with no bytes yet: the Java row has its
	// size, and the site does not count it twice.
	want(t, env, api+"docs/docs", `{"sites":[`+
		`{"name":"@routes/app","versionCount":3,"latestVersion":"3","latestPublishedAt":"T","sizeBytes":55},`+
		`{"name":"java-only","versionCount":1,"latestVersion":"9","latestPublishedAt":"T","sizeBytes":9},`+
		`{"name":"only-here","versionCount":1,"latestVersion":"1","latestPublishedAt":"T","sizeBytes":1}]}`)
	want(t, env, api+"docs/docs/@routes/app/versions", `{"versions":[`+
		`{"version":"3","fileCount":1,"sizeBytes":5,"publishedAt":"T","accessedAt":null,"metadata":{"git.branch.name":"main"}},`+
		`{"version":"2","fileCount":2,"sizeBytes":30,"publishedAt":"T","accessedAt":null,"metadata":{"git.branch.name":"main"}},`+
		`{"version":"1","fileCount":1,"sizeBytes":20,"publishedAt":"T","accessedAt":null,"metadata":{}}]}`)

	// The summary: the two stores together. Field by field, so the test
	// does not repeat the local sums of TestSummary.
	j.set("/artifacts/api/store/summary", `{"ociPerImageSumBytes":0,"ociUnionBytes":0,"ociMirrorBytes":0,"orphanBytes":0,"npmPublishedBytes":0,"npmProxyTarballBytes":0,`+
		`"npmProxyPackumentBytes":0,"mavenPublishedBytes":0,"mavenProxyBytes":0,"daemonBinaryBytes":0,"docsBytes":0,"sbomBytes":0,"goModuleBytes":0,"diskTotalBytes":0}`)
	_, alone := get(t, env, "/artifacts/api/store/summary")
	j.set("/artifacts/api/store/summary", `{"ociPerImageSumBytes":1,"ociUnionBytes":1,"ociMirrorBytes":1,"orphanBytes":1,"npmPublishedBytes":1,"npmProxyTarballBytes":1,`+
		`"npmProxyPackumentBytes":1,"mavenPublishedBytes":1,"mavenProxyBytes":1,"daemonBinaryBytes":1,"docsBytes":1,"sbomBytes":1,"goModuleBytes":1,"diskTotalBytes":1}`)
	_, together := get(t, env, "/artifacts/api/store/summary")
	if got := plusOne(t, alone); got != together || !strings.Contains(alone, `"daemonBinaryBytes":`+fmt.Sprint(len(daemon10)+len("daemon two-oh")+3)) {
		t.Errorf("the summary:\n alone    %s\n together %s", alone, together)
	}

	// Every read went there as a GET of the same path, without the query,
	// with the service's own bearer. This read uses the caller's token the
	// check below names: get mints a new one for each call.
	env.Request(t, "GET", api+"qits/images/team/app/tags", agent, "")
	j.mu.Lock()
	defer j.mu.Unlock()
	if len(j.seen) == 0 {
		t.Fatal("the Java service saw no explorer read")
	}
	for _, line := range j.seen {
		if !strings.Contains(line, "? Bearer ") {
			t.Errorf("the Java service saw %q: want no query and a bearer", line)
		}
	}
	// The service's own bearer goes there, never the caller's.
	if !contains(j.seen, api+"qits/images/team/app/tags? Bearer "+env.Idp.Own(t)) || contains(j.seen, api+"qits/images/team/app/tags? Bearer "+agent) {
		t.Errorf("the service's own bearer did not go to the Java service, or the caller's did: %q", j.seen)
	}
}

func indexOf(lines []string, part string) int {
	for i, l := range lines {
		if strings.Contains(l, part) {
			return i
		}
	}
	return -1
}

func contains(list []string, s string) bool {
	for _, l := range list {
		if l == s {
			return true
		}
	}
	return false
}

// plusOne adds 1 to every number of a flat JSON object of numbers.
func plusOne(t *testing.T, body string) string {
	t.Helper()
	var b strings.Builder
	for i := 0; i < len(body); {
		if body[i] < '0' || body[i] > '9' {
			b.WriteByte(body[i])
			i++
			continue
		}
		n := 0
		for ; i < len(body) && body[i] >= '0' && body[i] <= '9'; i++ {
			n = n*10 + int(body[i]-'0')
		}
		fmt.Fprint(&b, n+1)
	}
	return b.String()
}

// When the Java service fails (an error status, a refusal of this
// service's bearer, a cut body), every route lists this store alone: the
// same answer as when the Java service has nothing (review S1).
func TestUnionAnswersLocallyWhenJavaFails(t *testing.T) {
	j := &java{answers: map[string]string{}}
	env := start(t, j)
	stock(t, env)
	routes := []string{
		api + "qits/images", api + "qits/images/team/app/tags", api + "qits/images/team/app/manifests",
		api + "npm/packages", api + "npm/packages/left-pad/versions", api + "npm/packages/@scope/pkg/versions",
		api + "maven/maven-packages", api + "maven/maven-packages/eu.x:lib/versions",
		api + "daemons/daemons", api + "daemons/daemons/qits-ci-daemon/versions",
		api + "docs/docs", api + "docs/docs/@routes/app/versions",
		"/artifacts/api/store/summary",
	}
	// The Java service has no such repository (404): the local rows alone.
	alone := map[string]string{}
	for _, path := range routes {
		status, body := get(t, env, path)
		if status != 200 {
			t.Errorf("404 there: GET %s: %d %s", path, status, body)
		}
		alone[path] = body
	}
	if !strings.Contains(alone[api+"daemons/daemons"], `"qits-ci-daemon"`) {
		t.Errorf("404 there: %s", alone[api+"daemons/daemons"])
	}
	check := func(what string) {
		t.Helper()
		for _, path := range routes {
			env.Deps.Upstream.Resume()
			if got, out := get(t, env, path); got != 200 || out != alone[path] {
				t.Errorf("%s: GET %s: %d %s, want 200 %s", what, path, got, out, alone[path])
			}
			res, _ := env.Request(t, "GET", path, env.Idp.Agent(t), "")
			if res.Header.Get(upstream.Header) != "unavailable" || res.Header.Get("Cache-Control") != "no-store" {
				t.Errorf("%s: GET %s is not marked as this store's alone: %v", what, path, res.Header)
			}
		}
	}
	for _, status := range []int{500, 503, 403, 401} {
		j.status = status
		check(fmt.Sprint(status, " there"))
	}
	j.status = 0
	j.broken = true
	check("a cut body")
	j.broken = false

	// A refusal of this service comes before the Java service is asked.
	before := len(j.seen)
	for path, status := range map[string]int{
		api + "nope/images": 404, api + "npm/images": 400, api + "qits/images/x/tags?min-size=x": 400,
	} {
		if got, body := get(t, env, path); got != status {
			t.Errorf("GET %s: %d %s, want %d", path, got, body, status)
		}
	}
	if res, _ := env.Request(t, "GET", api+"qits/images", env.Idp.Mint(t, []string{"qits:git:external"}, nil), ""); res.StatusCode != 403 {
		t.Errorf("another role with the upstream on: %d, want 403", res.StatusCode)
	}
	if len(j.seen) != before {
		t.Errorf("a refused read went to the Java service: %q", j.seen[before:])
	}
}

// The Java service is gone (nothing listens): the local rows alone.
func TestUnionJavaDown(t *testing.T) {
	gone := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/artifacts/api/") {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				conn.Close()
			}
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	env := start(t, gone)
	publishDaemon(t, env, "qits-ci-daemon", "1.0", "x")
	for _, path := range []string{api + "daemons/daemons", api + "daemons/daemons/qits-ci-daemon/versions", api + "qits/images", "/artifacts/api/store/summary"} {
		env.Deps.Upstream.Resume()
		if status, body := get(t, env, path); status != 200 {
			t.Errorf("GET %s: %d %s, want 200", path, status, body)
		}
	}
}
