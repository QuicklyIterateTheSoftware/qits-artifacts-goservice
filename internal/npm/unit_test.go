package npm

import (
	"bytes"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
)

func TestJSONKeepsOrderNumbersAndEscapesAsJackson(t *testing.T) {
	cases := map[string]string{
		`{ "b" : 1 , "a" : [ 1.10 , -0 , 1e5 , 123456789012345678901234567890 ] }`: `{"b":1,"a":[1.10,-0,1e5,123456789012345678901234567890]}`,
		// A key set twice keeps its place and takes the last value.
		`{"a":1,"b":2,"a":3}`: `{"a":3,"b":2}`,
		// Jackson escapes only the quote, the backslash and control characters.
		`{"s":"\u00e9 \/ <&> \u2028 \" \\ \n \t \u0001 \u001f \ud83d\ude00"}`: "{\"s\":\"é / <&> \u2028 \\\" \\\\ \\n \\t \\u0001 \\u001F 😀\"}",
		`[true,false,null,"",{}]`: `[true,false,null,"",{}]`,
		// Text after the first value is ignored.
		`{"a":1} trailing`: `{"a":1}`,
	}
	for in, want := range cases {
		n, err := parseJSON([]byte(in))
		if err != nil || n.compact() != want {
			t.Errorf("%s: %q %v, want %q", in, n.compact(), err, want)
		}
	}
	for _, bad := range []string{`{`, `{"a"}`, `{"a":}`, `[1,]`, `{"a":1,}`, `01`, `1.`, `"a`, "\"a\nb\"", `"\x"`, `tru`, `{'a':1}`, `-`, `.5`} {
		if _, err := parseJSON([]byte(bad)); !errors.Is(err, errSyntax) {
			t.Errorf("%q: %v, want a syntax error", bad, err)
		}
	}
	for _, empty := range []string{``, " \n\t "} {
		if _, err := parseJSON([]byte(empty)); !errors.Is(err, errEmpty) {
			t.Errorf("%q: %v, want errEmpty", empty, err)
		}
	}
	if _, err := parseJSON([]byte(strings.Repeat("[", 1001) + strings.Repeat("]", 1001))); !errors.Is(err, errSyntax) {
		t.Errorf("nesting over the limit: %v", err)
	}
	if got := string(errorBody("a \"b\" — <c> \\ \n")); got != `{"error":"a \"b\" — <c> \\ \n"}` {
		t.Errorf("error body: %s", got)
	}
}

// A hooked string goes to the hook as a stream, one byte at a time too, and
// is not kept in the tree.
func TestJSONStreamsAHookedString(t *testing.T) {
	in := `{"keep":"x","_attachments":{"k":{"data":"ab\ncd\u0041\/","length":3}},"after":[{"data":"no"}]}`
	var got []string
	hook := func(path []string) func(io.Reader) any {
		if len(path) == 3 && path[0] == "_attachments" && path[2] == "data" {
			return func(r io.Reader) any {
				raw, _ := io.ReadAll(iotest.OneByteReader(r))
				got = append(got, string(raw))
				return len(raw)
			}
		}
		return nil
	}
	n, err := readJSON(iotest.OneByteReader(strings.NewReader(in)), hook)
	if err != nil || len(got) != 1 || got[0] != "ab\ncdA/" {
		t.Fatalf("stream: %q %v", got, err)
	}
	data := at(n, "_attachments", "k", "data")
	if data.kind != kStream || data.ref != 7 || at(n, "after").arr[0].obj.vals["data"].s != "no" || at(n, "keep").s != "x" {
		t.Errorf("tree: %s", n.compact())
	}
	// A hook that stops early: the reader skips the rest of the string.
	n, err = readJSON(strings.NewReader(in), func(path []string) func(io.Reader) any {
		if len(path) == 3 {
			return func(io.Reader) any { return nil }
		}
		return nil
	})
	if err != nil || at(n, "after").kind != kArray {
		t.Errorf("after an early stop: %s %v", n.compact(), err)
	}
	// A failed read of the source is that error, not a syntax error.
	boom := errors.New("boom")
	if _, err := readJSON(io.MultiReader(strings.NewReader(`{"_attachments":{"k":{"data":"abc`), iotest.ErrReader(boom)), hook); !errors.Is(err, boom) {
		t.Errorf("a failed source: %v", err)
	}
}

// The rules of java.util.Base64.getMimeDecoder().
func TestMimeBase64(t *testing.T) {
	ok := map[string]string{
		"":                 "",
		"aGVsbG8=":         "hello",
		"aGVsbG8":          "hello", // padding is not required
		"aGVs\r\nbG8=":     "hello", // line breaks are skipped
		"aG-Vs_bG8=!":      "hello", // so is every other foreign byte
		"aGk=":             "hi",
		"aGk":              "hi",
		"YQ==":             "a",
		"YQ":               "a",
		"YQ== \n":          "a", // only foreign bytes after the padding
		"YQ====":           "a",
		"aGVsbG8gd29ybGQ=": "hello world",
	}
	for in, want := range ok {
		got, err := io.ReadAll(newMimeDecoder(iotest.OneByteReader(strings.NewReader(in))))
		if err != nil || string(got) != want {
			t.Errorf("%q: %q %v, want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"Y", "Y=", "=", "YQ=", "YQ=x", "YQ=\n=", "YQ==YQ", "aGVsbG8=x", "aGVsb"} {
		d := newMimeDecoder(strings.NewReader(bad))
		if _, err := io.ReadAll(d); !errors.Is(err, errNotBase64) || !d.bad {
			t.Errorf("%q: %v, want errNotBase64", bad, err)
		}
	}
	// A large body in small reads.
	big := bytes.Repeat([]byte("0123456789abcdef"), 40000)
	got, err := io.ReadAll(newMimeDecoder(iotest.HalfReader(strings.NewReader(base64.StdEncoding.EncodeToString(big)))))
	if err != nil || !bytes.Equal(got, big) {
		t.Errorf("large: %d bytes, %v", len(got), err)
	}
	blank := newMimeDecoder(strings.NewReader(" \n\t"))
	_, _ = io.ReadAll(blank)
	if blank.nonBlank {
		t.Error("white space counted as text")
	}
}

func TestSemver(t *testing.T) {
	for _, bad := range []string{"", "1", "1.2", "v1.2.3", "01.2.3", "1.2.3-01", "1.2.3-", "1.2.3+", "1.2.3 ", "^1.2.3", "1.2.3-a..b", "latest"} {
		if _, ok := ParseSemver(bad); ok {
			t.Errorf("%q parsed", bad)
		}
	}
	// Ascending by precedence (semver.org, 11).
	order := []string{
		"1.0.0-alpha", "1.0.0-alpha.1", "1.0.0-alpha.beta", "1.0.0-beta", "1.0.0-beta.2", "1.0.0-beta.11", "1.0.0-rc.1", "1.0.0",
		"1.0.1", "1.1.0", "2.0.0", "10.0.0", "2026.801.63140-main.g0fe7780", "2026.801.63140", "2026.1102.235059", "99999999999999999999.0.0",
	}
	for i := range order {
		for j := range order {
			a, okA := ParseSemver(order[i])
			b, okB := ParseSemver(order[j])
			if !okA || !okB {
				t.Fatalf("%q or %q did not parse", order[i], order[j])
			}
			if got := sign(a.Compare(b)); got != sign(i-j) {
				t.Errorf("%s against %s: %d", order[i], order[j], got)
			}
		}
	}
	if a, _ := ParseSemver("1.0.0+a"); !func() bool { b, _ := ParseSemver("1.0.0+b"); return a.Compare(b) == 0 }() {
		t.Error("build metadata counted")
	}
	if p, _ := ParseSemver("1.0.0-main.gabc"); !p.IsPrerelease() {
		t.Error("prerelease not seen")
	}
	// CompareVersions: not semver is lowest; two such compare as text.
	if CompareVersions("zzz", "0.0.1") >= 0 || CompareVersions("0.0.1", "zzz") <= 0 || CompareVersions("abc", "abd") >= 0 || CompareVersions("x", "x") != 0 {
		t.Error("CompareVersions")
	}
}

func sign(n int) int {
	switch {
	case n < 0:
		return -1
	case n > 0:
		return 1
	}
	return 0
}

func TestLatestRuleSentences(t *testing.T) {
	cases := []struct{ current, candidate, want string }{
		{"1.0.0", "1.0.0", ""},
		{"1.0.0", "1.0.1", ""},
		{"1.0.0-rc.1", "1.0.0", ""},
		{"2.0.0", "1.0.0", "cannot move the latest dist-tag of p back from 2.0.0 to 1.0.0 — latest only ever moves forward; publish a higher version, or move a dist-tag other than latest"},
		{"2026.801.63140", "2026.801.63140-main.g0fe7780", "cannot move the latest dist-tag of p back from 2026.801.63140 to 2026.801.63140-main.g0fe7780 — latest only ever moves forward; publish a prerelease under its own dist-tag instead (npm publish --tag main)"},
		{"1.0.0", "next", "cannot move the latest dist-tag of p from 1.0.0 to next — next is not a semver version, so the two cannot be ordered; this registry publishes semver only"},
		{"old", "1.0.0", "cannot move the latest dist-tag of p from old to 1.0.0 — old is not a semver version, so the two cannot be ordered; this registry publishes semver only"},
		{"old", "new", "cannot move the latest dist-tag of p from old to new — old is not a semver version, so the two cannot be ordered; this registry publishes semver only"},
	}
	for _, c := range cases {
		err := latestMayMove("p", c.current, c.candidate)
		got := ""
		if err != nil {
			var r *refusal
			if !errors.As(err, &r) || r.status != 403 {
				t.Fatalf("%v", err)
			}
			got = r.message
		}
		if got != c.want {
			t.Errorf("%s -> %s:\n got %q\nwant %q", c.current, c.candidate, got, c.want)
		}
	}
}

func TestPackageNames(t *testing.T) {
	for raw, want := range map[string]packageName{
		"left-pad":         {"left-pad", "left-pad"},
		"@qits%2fangular":  {"@qits/angular", "angular"},
		"@qits%2Fangular":  {"@qits/angular", "angular"},
		"@qits/angular":    {"@qits/angular", "angular"},
		"Upper.Case_~name": {"Upper.Case_~name", "Upper.Case_~name"},
		"UPPER":            {"UPPER", "UPPER"},
	} {
		got, err := parsePackage(raw)
		if want.full == "" {
			if err == nil {
				t.Errorf("%q parsed", raw)
			}
			continue
		}
		if err != nil || got != want {
			t.Errorf("%q: %+v %v", raw, got, err)
		}
	}
	for raw, want := range map[string]string{
		"":                       "not a valid npm package name: ",
		".hidden":                "not a valid npm package name: .hidden",
		"@x":                     "a scoped package must be written @scope/name, not: @x",
		"@/x":                    "a scoped package must be written @scope/name, not: @/x",
		"@x/":                    "a scoped package must be written @scope/name, not: @x/",
		"@x/.y":                  "not a valid npm package name: @x/.y",
		strings.Repeat("a", 215): "not a valid npm package name: " + strings.Repeat("a", 215),
	} {
		_, err := parsePackage(raw)
		var r *refusal
		if !errors.As(err, &r) || r.status != 400 || r.message != want {
			t.Errorf("%q: %v", raw, err)
		}
	}
	p := packageName{"@qits/Angular", "Angular"}
	for file, want := range map[string]string{
		"Angular-1.0.0.tgz": "1.0.0", "angular-1.0.0-rc.1.tgz": "1.0.0-rc.1", "ANGULAR-x.tgz": "x",
		"Angular-.tgz": "", "angular.tgz": "", "other-1.0.0.tgz": "", "Angular-1.0.0.tar": "",
	} {
		if got, _ := p.versionOfTarball(file); got != want {
			t.Errorf("%s: %q", file, got)
		}
	}
	if p.escaped() != "@qits%2fAngular" || p.tarballFile("1.0.0") != "Angular-1.0.0.tgz" {
		t.Errorf("escaped %q, file %q", p.escaped(), p.tarballFile("1.0.0"))
	}
}

func TestRouteGrammar(t *testing.T) {
	match := map[string]string{
		"/artifacts/npm/npm/left-pad":                               "packument",
		"/artifacts/npm/npm/@qits%2fangular":                        "packument",
		"/artifacts/npm/npm/@qits%2Fangular":                        "packument",
		"/artifacts/npm/npm/@qits/angular":                          "packument",
		"/artifacts/npm/npm/left-pad/-/left-pad-1.0.0.tgz":          "tarball",
		"/artifacts/npm/npm/@qits/angular/-/angular-1.0.0+b.tgz":    "tarball",
		"/artifacts/npm/npm/@qits%2fangular/-/angular-1.0.0.tgz":    "tarball",
		"/artifacts/npm/npm/-/package/left-pad/dist-tags":           "dist-tags",
		"/artifacts/npm/npm/-/package/@qits%2fangular/dist-tags":    "dist-tags",
		"/artifacts/npm/npm/-/package/@qits/angular/dist-tags/main": "dist-tag",
		"/artifacts/npm/my.repo-1/-/ping":                           "ping",
		"/artifacts/npm":                                            "",
		"/artifacts/npm/":                                           "",
		"/artifacts/npm/npm":                                        "",
		"/artifacts/npm/npm/":                                       "",
		"/artifacts/npm/npm/left-pad/":                              "",
		"/artifacts/npm/NPM/left-pad":                               "",
		"/artifacts/npm/npm/.hidden":                                "",
		"/artifacts/npm/npm/_private":                               "",
		"/artifacts/npm/npm/@qits":                                  "",
		"/artifacts/npm/npm/@qits/":                                 "",
		"/artifacts/npm/npm/a/b":                                    "",
		"/artifacts/npm/npm/@a%2Eb":                                 "",
		"/artifacts/npm/npm/-/v1/search":                            "",
		"/artifacts/npm/npm/-/whoami":                               "",
		"/artifacts/npm/npm/-/npm/v1/security/audits/quick":         "",
		"/artifacts/npm/npm/-/user/org.couchdb.user:x":              "",
		"/artifacts/npm/npm/-/package/left-pad/dist-tags/":          "",
		"/artifacts/npm/npm/-/package/left-pad/dist-tags/bad tag":   "",
		"/artifacts/npm/npm/-/package/left-pad/dist-tags/.x":        "",
		"/artifacts/npm/npm/left-pad/-/left-pad-1.0.0.tar.gz":       "",
		"/artifacts/npm/npm/left-pad/-/.x.tgz":                      "",
		"/artifacts/npm/npm/-/ping/":                                "",
	}
	routes := []struct {
		name string
		re   interface{ MatchString(string) bool }
	}{{"dist-tags", routeDistTags}, {"dist-tag", routeDistTag}, {"tarball", routeTarball}, {"packument", routePackument}, {"ping", routePing}}
	for path, want := range match {
		got := ""
		for _, r := range routes {
			if r.re.MatchString(path) {
				got += r.name
			}
		}
		if got != want {
			t.Errorf("%s: %q, want %q", path, got, want)
		}
	}
}

func TestExternalBase(t *testing.T) {
	cases := []struct {
		host    string
		tls     bool
		headers []string
		want    string
	}{
		{"host:8080", false, nil, "http://host:8080/artifacts/npm/npm"},
		{"host", true, nil, "https://host/artifacts/npm/npm"},
		{"inner:8080", false, []string{"X-Forwarded-Host", "qits.example", "X-Forwarded-Proto", "https"}, "https://qits.example/artifacts/npm/npm"},
		{"inner:8080", false, []string{"X-Forwarded-Host", "localhost", "X-Forwarded-Proto", "http", "X-Forwarded-Port", "8080"}, "http://localhost:8080/artifacts/npm/npm"},
		{"inner:8080", false, []string{"X-Forwarded-Host", "qits.example", "X-Forwarded-Proto", "https", "X-Forwarded-Port", "443"}, "https://qits.example/artifacts/npm/npm"},
		{"inner:8080", false, []string{"X-Forwarded-Host", "qits.example", "X-Forwarded-Proto", "http", "X-Forwarded-Port", "80"}, "http://qits.example/artifacts/npm/npm"},
		// A comma list: the first entry. No forwarded scheme: the connection's.
		{"inner", true, []string{"X-Forwarded-Host", " a.example , b.example", "X-Forwarded-Proto", "HTTPS, http", "X-Forwarded-Port", "8443, 80"}, "https://a.example:8443/artifacts/npm/npm"},
		{"inner", true, []string{"X-Forwarded-Host", "a.example"}, "https://a.example/artifacts/npm/npm"},
		{"inner", false, []string{"X-Forwarded-Host", "a.example:9000", "X-Forwarded-Port", "8443"}, "http://a.example:9000/artifacts/npm/npm"},
		// An IPv6 literal has a colon, so the port is never added to it.
		{"inner", false, []string{"X-Forwarded-Host", "[::1]", "X-Forwarded-Port", "8443"}, "http://[::1]/artifacts/npm/npm"},
		// A blank forwarded host counts as absent.
		{"dialled:1", false, []string{"X-Forwarded-Host", " ", "X-Forwarded-Proto", "https"}, "http://dialled:1/artifacts/npm/npm"},
		{"inner", false, []string{"X-Forwarded-Host", "bad host"}, ""},
		{"inner", false, []string{"X-Forwarded-Host", "a.example", "X-Forwarded-Proto", "ftp"}, ""},
		{"bad/host", false, nil, ""},
	}
	for _, c := range cases {
		r := httptest.NewRequest("GET", "/artifacts/npm/npm/x", nil)
		r.Host = c.host
		if c.tls {
			r.TLS = &tls.ConnectionState{}
		}
		for i := 0; i < len(c.headers); i += 2 {
			r.Header.Set(c.headers[i], c.headers[i+1])
		}
		got, err := externalBase(r, Mount, "npm")
		var refused *refusal
		switch {
		case c.want == "" && (!errors.As(err, &refused) || refused.status != 400 ||
			refused.message != "cannot build an absolute tarball url from this request's Host/X-Forwarded-* headers"):
			t.Errorf("%v %v: %q %v, want the 400", c.host, c.headers, got, err)
		case c.want != "" && (err != nil || got != c.want):
			t.Errorf("%v %v: %q %v, want %q", c.host, c.headers, got, err, c.want)
		}
	}
}
