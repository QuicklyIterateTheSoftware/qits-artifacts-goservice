package explorer_test

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

// stocked is a store with a few artifacts of every kind the explorer lists,
// all published through the families' own routes by a CI run.
type stocked struct {
	env        *testkit.Env
	i1, i2     image // team/app: 1.0 -> i1; 2.0 and latest -> i2. One shared layer.
	old, fresh image // base: v1 named old, then fresh. old has no tag any more.
	tarballs   map[string][]byte
	fileBytes  int // every file outside the OCI store
}

func stock(t *testing.T, env *testkit.Env) *stocked {
	t.Helper()
	s := &stocked{env: env, tarballs: map[string][]byte{}}

	s.i1, s.i2 = buildImage(`{"architecture":"amd64","n":1}`, "the shared layer"), buildImage(`{"architecture":"amd64","n":2}`, "the shared layer")
	push(t, env, "team/app", "1.0", s.i1)
	push(t, env, "team/app", "2.0", s.i2)
	push(t, env, "team/app", "latest", s.i2)
	s.old, s.fresh = buildImage(`{"n":3}`, "old layer"), buildImage(`{"n":4}`, "fresh layer!")
	push(t, env, "base", "v1", s.old)
	push(t, env, "base", "v1", s.fresh)

	for _, v := range []struct{ name, version, tag string }{
		{"left-pad", "1.0.0", "latest"}, {"left-pad", "1.10.0", "latest"}, {"left-pad", "1.9.0", "next"},
		{"@scope/pkg", "0.1.0", "beta"},
	} {
		tarball := publishNpm(t, env, v.name, v.version, v.tag)
		s.tarballs[v.name+"@"+v.version] = tarball
		s.fileBytes += len(tarball)
	}

	for path, content := range map[string]string{
		"eu/x/lib/1.0/lib-1.0.pom":        "<project>1.0</project>",
		"eu/x/lib/1.0/lib-1.0.jar":        "jar bytes",
		"eu/x/lib/1.10/lib-1.10.pom":      "<project>1.10</project>",
		"eu/x/lib/1.9/lib-1.9.pom":        "<project>1.9</project>",
		"org/other/tool/2.0/tool-2.0.pom": "<project>tool</project>",
	} {
		publishMaven(t, env, path, content)
		s.fileBytes += len(content)
	}

	// Two versions with the same bytes: the daemon's size counts them once.
	publishDaemon(t, env, "qits-ci-daemon", "1.0", "the same binary")
	publishDaemon(t, env, "qits-ci-daemon", "2.0", "the same binary")
	publishDaemon(t, env, "other", "0.1", "another")
	s.fileBytes += 2*len("the same binary") + len("another")

	// "hello" is at two paths of version 1 and again in version 2.
	publishDocs(t, env, "@routes/app", "1", map[string]string{"index.html": "hello", "copy.html": "hello", "a.txt": "aaa"},
		map[string]string{"git.branch.name": "main", "git.commit.hash": "<abc&def>"})
	publishDocs(t, env, "@routes/app", "2", map[string]string{"index.html": "hello", "b.txt": "bbbb"}, nil)
	publishDocs(t, env, "guide", "1.0", map[string]string{"index.html": "<html>"}, nil)
	s.fileBytes += 5 + 5 + 3 + 5 + 4 + 6
	return s
}

// Every list of a stocked store, with the upstream off: the whole body, key
// order included.
func TestLists(t *testing.T) {
	env := start(t, nil)
	s := stock(t, env)
	shared := len("the shared layer")
	app := s.i1.size() + s.i2.size() - shared
	base := s.old.size() + s.fresh.size()

	want(t, env, api+"qits/images", fmt.Sprintf(
		`{"images":[{"name":"base","tagCount":1,"manifestCount":2,"sizeBytes":%d},{"name":"team/app","tagCount":3,"manifestCount":2,"sizeBytes":%d}]}`, base, app))

	tags := fmt.Sprintf(`{"tags":[`+
		`{"tag":"1.0","digest":"%s","sizeBytes":%d,"createdAt":"T","accessedAt":null},`+
		`{"tag":"2.0","digest":"%s","sizeBytes":%d,"createdAt":"T","accessedAt":null},`+
		`{"tag":"latest","digest":"%s","sizeBytes":%d,"createdAt":"T","accessedAt":null}]}`,
		s.i1.digest(), s.i1.size(), s.i2.digest(), s.i2.size(), s.i2.digest(), s.i2.size())
	// A name with a slash: literal and percent-encoded are the same image.
	want(t, env, api+"qits/images/team/app/tags", tags)
	want(t, env, api+"qits/images/team%2Fapp/tags", tags)
	want(t, env, api+"qits/images/team%2fapp/tags", tags)

	manifestLine := func(i image, tags string) string {
		return fmt.Sprintf(`{"digest":"%s","mediaType":"%s","sizeBytes":%d,"createdAt":"T","accessedAt":null,"tags":[%s]}`, i.digest(), manifestType, i.size(), tags)
	}
	lines := []string{manifestLine(s.i1, `"1.0"`), manifestLine(s.i2, `"2.0","latest"`)}
	sort.Strings(lines) // by digest: the digest is the first field
	want(t, env, api+"qits/images/team/app/manifests", `{"manifests":[`+strings.Join(lines, ",")+`]}`)
	want(t, env, api+"qits/images/team%2Fapp/manifests", `{"manifests":[`+strings.Join(lines, ",")+`]}`)
	// A manifest that no tag names any more is still listed, with no tags.
	lines = []string{manifestLine(s.old, ``), manifestLine(s.fresh, `"v1"`)}
	sort.Strings(lines)
	want(t, env, api+"qits/images/base/manifests", `{"manifests":[`+strings.Join(lines, ",")+`]}`)
	want(t, env, api+"qits/images/base/tags", fmt.Sprintf(
		`{"tags":[{"tag":"v1","digest":"%s","sizeBytes":%d,"createdAt":"T","accessedAt":null}]}`, s.fresh.digest(), s.fresh.size()))

	want(t, env, api+"npm/packages",
		`{"packages":[{"name":"@scope/pkg","versionCount":1,"latest":null},{"name":"left-pad","versionCount":3,"latest":"1.10.0"}]}`)
	size := func(key string) int { return len(s.tarballs[key]) }
	// By version text, not semver: 1.10.0 is before 1.9.0.
	want(t, env, api+"npm/packages/left-pad/versions", fmt.Sprintf(`{"versions":[`+
		`{"version":"1.0.0","tarballSizeBytes":%d,"publishedAt":"T","accessedAt":null,"distTags":[]},`+
		`{"version":"1.10.0","tarballSizeBytes":%d,"publishedAt":"T","accessedAt":null,"distTags":["latest"]},`+
		`{"version":"1.9.0","tarballSizeBytes":%d,"publishedAt":"T","accessedAt":null,"distTags":["next"]}]}`,
		size("left-pad@1.0.0"), size("left-pad@1.10.0"), size("left-pad@1.9.0")))
	scoped := fmt.Sprintf(`{"versions":[{"version":"0.1.0","tarballSizeBytes":%d,"publishedAt":"T","accessedAt":null,"distTags":["beta"]}]}`, size("@scope/pkg@0.1.0"))
	want(t, env, api+"npm/packages/@scope/pkg/versions", scoped)
	want(t, env, api+"npm/packages/@scope%2Fpkg/versions", scoped)
	want(t, env, api+"npm/packages/%40scope%2Fpkg/versions", scoped)

	want(t, env, api+"maven/maven-packages", fmt.Sprintf(
		`{"packages":[{"name":"eu.x:lib","versionCount":3,"sizeBytes":%d},{"name":"org.other:tool","versionCount":1,"sizeBytes":%d}]}`,
		len("<project>1.0</project>")+len("jar bytes")+len("<project>1.10</project>")+len("<project>1.9</project>"), len("<project>tool</project>")))
	want(t, env, api+"maven/maven-packages/eu.x:lib/versions", fmt.Sprintf(`{"versions":[`+
		`{"version":"1.0","files":["lib-1.0.jar","lib-1.0.pom"],"sizeBytes":%d,"publishedAt":"T"},`+
		`{"version":"1.10","files":["lib-1.10.pom"],"sizeBytes":%d,"publishedAt":"T"},`+
		`{"version":"1.9","files":["lib-1.9.pom"],"sizeBytes":%d,"publishedAt":"T"}]}`,
		len("<project>1.0</project>")+len("jar bytes"), len("<project>1.10</project>"), len("<project>1.9</project>")))
	want(t, env, api+"maven/maven-packages/eu.x%3Alib/versions", fmt.Sprintf(`{"versions":[`+
		`{"version":"1.0","files":["lib-1.0.jar","lib-1.0.pom"],"sizeBytes":%d,"publishedAt":"T"},`+
		`{"version":"1.10","files":["lib-1.10.pom"],"sizeBytes":%d,"publishedAt":"T"},`+
		`{"version":"1.9","files":["lib-1.9.pom"],"sizeBytes":%d,"publishedAt":"T"}]}`,
		len("<project>1.0</project>")+len("jar bytes"), len("<project>1.10</project>"), len("<project>1.9</project>")))

	binary := "the same binary"
	want(t, env, api+"daemons/daemons", fmt.Sprintf(`{"daemons":[`+
		`{"name":"other","versionCount":1,"latestVersion":"0.1","latestPublishedAt":"T","sizeBytes":%d},`+
		`{"name":"qits-ci-daemon","versionCount":2,"latestVersion":"2.0","latestPublishedAt":"T","sizeBytes":%d}]}`, len("another"), len(binary)))
	// Newest first.
	want(t, env, api+"daemons/daemons/qits-ci-daemon/versions", fmt.Sprintf(`{"versions":[`+
		`{"version":"2.0","digest":"sha256:%s","sizeBytes":%d,"publishedAt":"T","accessedAt":null},`+
		`{"version":"1.0","digest":"sha256:%s","sizeBytes":%d,"publishedAt":"T","accessedAt":null}]}`,
		sha([]byte(binary)), len(binary), sha([]byte(binary)), len(binary)))

	// The site: "hello" once, "aaa", "bbbb". Version 1: "hello" once, "aaa".
	want(t, env, api+"docs/docs", `{"sites":[`+
		`{"name":"@routes/app","versionCount":2,"latestVersion":"2","latestPublishedAt":"T","sizeBytes":12},`+
		`{"name":"guide","versionCount":1,"latestVersion":"1.0","latestPublishedAt":"T","sizeBytes":6}]}`)
	// < > and & are written as they are, as Jackson does.
	versions := `{"versions":[` +
		`{"version":"2","fileCount":2,"sizeBytes":9,"publishedAt":"T","accessedAt":null,"metadata":{}},` +
		`{"version":"1","fileCount":3,"sizeBytes":8,"publishedAt":"T","accessedAt":null,"metadata":{"git.branch.name":"main","git.commit.hash":"<abc&def>"}}]}`
	want(t, env, api+"docs/docs/@routes/app/versions", versions)
	want(t, env, api+"docs/docs/@routes%2Fapp/versions", versions)
	want(t, env, api+"docs/docs/%40routes%2Fapp/versions", versions)
}

// A repository that is not there, one of another type, and names nobody
// published.
func TestRefusalsAndEmptyLists(t *testing.T) {
	env := start(t, nil)
	for _, c := range []struct {
		path   string
		status int
		body   string
	}{
		{"nope/images", 404, `{"message":"No such artifacts repository: nope"}`},
		{"nope/images/x/tags", 404, `{"message":"No such artifacts repository: nope"}`},
		{"nope/images/x/manifests", 404, `{"message":"No such artifacts repository: nope"}`},
		{"nope/packages", 404, `{"message":"No such artifacts repository: nope"}`},
		{"nope/packages/x/versions", 404, `{"message":"No such artifacts repository: nope"}`},
		{"nope/maven-packages", 404, `{"message":"No such artifacts repository: nope"}`},
		{"nope/maven-packages/g:a/versions", 404, `{"message":"No such artifacts repository: nope"}`},
		{"nope/daemons", 404, `{"message":"No such artifacts repository: nope"}`},
		{"nope/daemons/x/versions", 404, `{"message":"No such artifacts repository: nope"}`},
		{"nope/docs", 404, `{"message":"No such artifacts repository: nope"}`},
		{"nope/docs/x/versions", 404, `{"message":"No such artifacts repository: nope"}`},

		{"npm/images", 400, `{"message":"Repository 'npm' is npm-packages, not oci-images"}`},
		{"maven/images/x/tags", 400, `{"message":"Repository 'maven' is maven-packages, not oci-images"}`},
		{"ci-videos/images/x/y/manifests", 400, `{"message":"Repository 'ci-videos' is ci-videos, not oci-images"}`},
		{"qits/packages", 400, `{"message":"Repository 'qits' is oci-images, not npm-packages"}`},
		{"go/packages/x/versions", 400, `{"message":"Repository 'go' is go-modules, not npm-packages"}`},
		{"npm/maven-packages", 400, `{"message":"Repository 'npm' is npm-packages, not maven-packages"}`},
		{"sboms/maven-packages/g:a/versions", 400, `{"message":"Repository 'sboms' is sboms, not maven-packages"}`},
		{"docs/daemons", 400, `{"message":"Repository 'docs' is docs, not daemon-binaries"}`},
		{"docs/daemons/x/versions", 400, `{"message":"Repository 'docs' is docs, not daemon-binaries"}`},
		{"daemons/docs", 400, `{"message":"Repository 'daemons' is daemon-binaries, not docs"}`},
		{"daemons/docs/x/versions", 400, `{"message":"Repository 'daemons' is daemon-binaries, not docs"}`},

		// Nothing published: empty lists, never 404 and never null.
		{"qits/images", 200, `{"images":[]}`},
		{"qits/images/none/tags", 200, `{"tags":[]}`},
		{"qits/images/no/such/image/manifests", 200, `{"manifests":[]}`},
		// The pattern is greedy: this is the image "x/tags".
		{"qits/images/x/tags/tags", 200, `{"tags":[]}`},
		{"npm/packages", 200, `{"packages":[]}`},
		{"npm/packages/none/versions", 200, `{"versions":[]}`},
		{"npm/packages/@none/such/versions", 200, `{"versions":[]}`},
		{"maven/maven-packages", 200, `{"packages":[]}`},
		{"maven/maven-packages/g:a/versions", 200, `{"versions":[]}`},
		{"maven/maven-packages/not-a-coordinate/versions", 200, `{"versions":[]}`},
		{"maven/maven-packages/g:a:b/versions", 200, `{"versions":[]}`},
		{"daemons/daemons", 200, `{"daemons":[]}`},
		{"daemons/daemons/none/versions", 200, `{"versions":[]}`},
		{"docs/docs", 200, `{"sites":[]}`},
		{"docs/docs/none/versions", 200, `{"versions":[]}`},
		{"docs/docs/@none/such/versions", 200, `{"versions":[]}`},
		// A name that is no directory name: no such site.
		{"docs/docs/a%20b/x%3F/versions", 200, `{"versions":[]}`},
		// A NUL byte in the path: 400 before any route.
		{"daemons/daemons/x%00/versions", 400, "the path holds a NUL byte or bytes that are not UTF-8"},
		{"no%00pe/docs", 400, "the path holds a NUL byte or bytes that are not UTF-8"},
	} {
		status, body := get(t, env, api+c.path)
		if status != c.status || body != c.body {
			t.Errorf("GET %s: %d %s, want %d %s", c.path, status, body, c.status, c.body)
		}
	}
	// Not a route: a name with no list after it.
	for _, path := range []string{"qits/images/x", "qits/images/x/y", "npm/packages/x", "maven/maven-packages/g:a", "docs/docs/x", "daemons/daemons/x", "daemons/daemons/x/y/versions"} {
		if status, body := get(t, env, api+path); status != 404 {
			t.Errorf("GET %s: %d %s, want 404", path, status, body)
		}
	}
}

// Who may read: the four read roles, on every route. No credential is 401
// (the gate), another role 403.
func TestRoles(t *testing.T) {
	env := start(t, nil)
	routes := []string{
		api + "qits/images", api + "qits/images/x/tags", api + "qits/images/x/y/tags", api + "qits/images/x/manifests", api + "qits/images/x/y/manifests",
		api + "npm/packages", api + "npm/packages/x/versions", api + "npm/packages/@s/x/versions",
		api + "maven/maven-packages", api + "maven/maven-packages/g:a/versions",
		api + "daemons/daemons", api + "daemons/daemons/x/versions",
		api + "docs/docs", api + "docs/docs/x/versions", api + "docs/docs/@s/x/versions",
		"/artifacts/api/store/summary",
	}
	callers := []struct {
		name, bearer string
		want         int
	}{
		{"no credential", "", 401},
		{"another role", env.Idp.Mint(t, []string{"qits:git:external"}, nil), 403},
		{"no role", env.Idp.Mint(t, nil, nil), 403},
		{"admin", env.Idp.Admin(t), 200},
		{"agent", env.Idp.Agent(t), 200},
		{"system", env.Idp.System(t), 200},
		{"ci-run", env.Idp.CIRun(t), 200},
	}
	for _, path := range routes {
		for _, c := range callers {
			if res, body := env.Request(t, "GET", path, c.bearer, ""); res.StatusCode != c.want {
				t.Errorf("GET %s as %s: %d %s, want %d", path, c.name, res.StatusCode, body, c.want)
			}
		}
		// Reads only.
		for _, method := range []string{"POST", "PUT", "DELETE"} {
			if res, _ := env.Request(t, method, path, env.Idp.System(t), "{}"); res.StatusCode != 405 && res.StatusCode != 404 {
				t.Errorf("%s %s: %d, want 405 or 404", method, path, res.StatusCode)
			}
		}
	}
}

// The filters of the tag and manifest lists.
func TestFilters(t *testing.T) {
	env := start(t, nil)
	s := stock(t, env)

	for _, c := range []struct{ query, message string }{
		{"accessed-after=yesterday", "accessed-after must be an ISO-8601 instant"},
		{"accessed-before=2026-13-01T00:00:00Z", "accessed-before must be an ISO-8601 instant"},
		{"created-after=1", "created-after must be an ISO-8601 instant"},
		{"created-before=x", "created-before must be an ISO-8601 instant"},
		{"min-size=big", "min-size must be an integer"},
		{"max-size=1.5", "max-size must be an integer"},
		{"never-accessed=yes", "never-accessed must be true or false"},
		{"min-size=-1", "size bounds must be non-negative"},
		{"max-size=-1", "size bounds must be non-negative"},
		{"min-size=5&max-size=4", "min-size must not exceed max-size"},
		{"accessed-after=2026-02-01T00:00:00Z&accessed-before=2026-01-01T00:00:00Z", "accessed-after must not exceed accessed-before"},
		{"created-after=2026-02-01T00:00:00Z&created-before=2026-01-01T00:00:00Z", "created-after must not exceed created-before"},
		{"never-accessed=TRUE&accessed-after=2026-01-01T00:00:00Z", "never-accessed=true cannot be combined with access bounds"},
		// The first value that does not parse is named, in the Java order.
		{"max-size=x&created-after=x", "created-after must be an ISO-8601 instant"},
	} {
		for _, list := range []string{"tags", "manifests"} {
			// The filter is read before the repository: also a 400 there.
			for _, repo := range []string{"qits", "nope"} {
				path := api + repo + "/images/team/app/" + list + "?" + c.query
				status, body := get(t, env, path)
				if want := `{"message":"` + c.message + `"}`; status != 400 || body != want {
					t.Errorf("GET %s: %d %s, want 400 %s", path, status, body, want)
				}
			}
		}
	}

	names := func(path, list, field string) string {
		t.Helper()
		status, body := get(t, env, path)
		if status != 200 {
			t.Fatalf("GET %s: %d %s", path, status, body)
		}
		var doc map[string][]map[string]any
		if err := json.Unmarshal([]byte(body), &doc); err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, row := range doc[list] {
			out = append(out, row[field].(string))
		}
		return strings.Join(out, " ")
	}
	tags := func(query string) string { return names(api+"qits/images/team/app/tags?"+query, "tags", "tag") }
	manifests := func(query string) string {
		return names(api+"qits/images/team/app/manifests?"+query, "manifests", "digest")
	}
	both := []string{s.i1.digest(), s.i2.digest()}
	sort.Strings(both)
	all := strings.Join(both, " ")

	// Read the manifest by the tag 1.0: the tag and its manifest are read now.
	if res, body := env.Request(t, "GET", "/v2/qits/team/app/manifests/1.0", env.Idp.Agent(t), ""); res.StatusCode != 200 {
		t.Fatalf("reading the manifest: %d %s", res.StatusCode, body)
	}
	eventually(t, "the access time of the tag 1.0", func() bool { return tags("never-accessed=false") == "1.0" })

	// The two images differ in size by nothing but their config and manifest.
	small, large := s.i1.size(), s.i2.size()
	if small > large {
		small, large = large, small
	}
	for _, c := range []struct{ query, tags, manifests string }{
		{"", "1.0 2.0 latest", all},
		{"never-accessed=", "1.0 2.0 latest", all},
		{"min-size=%20", "1.0 2.0 latest", all},
		{"never-accessed=true", "2.0 latest", s.i2.digest()},
		{"never-accessed=False", "1.0", s.i1.digest()},
		{"accessed-after=2000-01-01T00:00:00Z", "1.0", s.i1.digest()},
		{"accessed-before=2100-01-01T00:00:00Z", "1.0", s.i1.digest()},
		{"accessed-before=2000-01-01T00:00:00Z", "", ""},
		{"accessed-after=2100-01-01T00:00:00Z", "", ""},
		{"created-after=2000-01-01T00:00:00Z", "1.0 2.0 latest", all},
		{"created-after=2100-01-01T00:00:00.5Z", "", ""},
		{"created-before=2100-01-01T00:00:00Z", "1.0 2.0 latest", all},
		{"created-before=2000-01-01T00:00:00Z", "", ""},
		{fmt.Sprintf("min-size=%d&max-size=%d", small, large), "1.0 2.0 latest", all},
		{fmt.Sprintf("min-size=%d", large+1), "", ""},
		{fmt.Sprintf("max-size=%d", small-1), "", ""},
		{"min-size=0&max-size=0", "", ""},
	} {
		if got := tags(c.query); got != c.tags {
			t.Errorf("tags?%s: %q, want %q", c.query, got, c.tags)
		}
		if got := manifests(c.query); got != c.manifests {
			t.Errorf("manifests?%s: %q, want %q", c.query, got, c.manifests)
		}
	}
	// An instant bound is inclusive: the tag's own createdAt passes both ways.
	status, body := get(t, env, api+"qits/images/base/tags")
	var doc struct {
		Tags []struct{ CreatedAt string } `json:"tags"`
	}
	if err := json.Unmarshal([]byte(body), &doc); err != nil || status != 200 || len(doc.Tags) != 1 {
		t.Fatalf("%d %s %v", status, body, err)
	}
	at := doc.Tags[0].CreatedAt
	if got := names(api+"qits/images/base/tags?created-after="+at+"&created-before="+at, "tags", "tag"); got != "v1" {
		t.Errorf("an inclusive created bound of %s: %q, want v1", at, got)
	}
}

// The store summary of a stocked store.
func TestSummary(t *testing.T) {
	env := start(t, nil)
	want(t, env, "/artifacts/api/store/summary", `{"ociPerImageSumBytes":0,"ociUnionBytes":0,"ociMirrorBytes":0,"orphanBytes":0,`+
		`"npmPublishedBytes":0,"npmProxyTarballBytes":0,"npmProxyPackumentBytes":0,"mavenPublishedBytes":0,"mavenProxyBytes":0,`+
		`"daemonBinaryBytes":0,"docsBytes":0,"sbomBytes":0,"goModuleBytes":0,"diskTotalBytes":0}`)

	s := stock(t, env)
	// An SBOM and a CI blob too: the first has its own figure, the second
	// counts only in the total.
	sbomDoc := `{"bomFormat":"CycloneDX","specVersion":"1.6","version":1,"components":[]}`
	put(t, env, "PUT", "/artifacts/sboms/maven/eu.x:lib/-/1.0", "application/vnd.cyclonedx+json", []byte(sbomDoc), nil)
	blob := []byte("a screenshot")
	res, out := send(t, env, "POST", api+"ci-baselines/blobs", env.Idp.CIRun(t), "image/png", blob,
		map[string]string{"X-Artifacts-Meta-git.repository.name": "r", "X-Artifacts-Meta-qits.path": "p"})
	if res.StatusCode != 201 && res.StatusCode != 200 {
		t.Fatalf("uploading a blob: %d %s", res.StatusCode, out)
	}

	shared := len("the shared layer")
	perImage := s.i1.size() + s.i2.size() - shared + s.old.size() + s.fresh.size()
	npmBytes := 0
	for _, tarball := range s.tarballs {
		npmBytes += len(tarball)
	}
	mavenBytes := len("<project>1.0</project>") + len("jar bytes") + len("<project>1.10</project>") + len("<project>1.9</project>") + len("<project>tool</project>")
	want(t, env, "/artifacts/api/store/summary", fmt.Sprintf(`{"ociPerImageSumBytes":%d,"ociUnionBytes":%d,"ociMirrorBytes":0,"orphanBytes":0,`+
		`"npmPublishedBytes":%d,"npmProxyTarballBytes":0,"npmProxyPackumentBytes":0,"mavenPublishedBytes":%d,"mavenProxyBytes":0,`+
		`"daemonBinaryBytes":%d,"docsBytes":%d,"sbomBytes":%d,"goModuleBytes":0,"diskTotalBytes":%d}`,
		perImage, perImage, npmBytes, mavenBytes,
		len("the same binary")+len("another"), // the same binary of two versions counts once
		5+3+4+6,                               // hello, aaa, bbbb, <html>: each once
		len(sbomDoc),
		s.fileBytes+len(sbomDoc)+len(blob)+perImage)) // every file as it is on the volume, and the images

	// The figures of a type are the ones the repository list shows.
	status, body := get(t, env, "/artifacts/api/repositories")
	var list struct {
		Repositories []struct {
			Name      string
			SizeBytes int64
		}
	}
	if err := json.Unmarshal([]byte(body), &list); err != nil || status != 200 {
		t.Fatalf("%d %s %v", status, body, err)
	}
	sizes := map[string]int64{}
	for _, r := range list.Repositories {
		sizes[r.Name] = r.SizeBytes
	}
	_, body = get(t, env, "/artifacts/api/store/summary")
	var sum map[string]int64
	if err := json.Unmarshal([]byte(body), &sum); err != nil {
		t.Fatal(err)
	}
	for field, repo := range map[string]string{
		"ociUnionBytes": "qits", "npmPublishedBytes": "npm", "mavenPublishedBytes": "maven", "daemonBinaryBytes": "daemons",
		"docsBytes": "docs", "sbomBytes": "sboms", "goModuleBytes": "go",
	} {
		if sum[field] != sizes[repo] {
			t.Errorf("%s is %d, the repository list has %d for %s", field, sum[field], sizes[repo], repo)
		}
	}
}
