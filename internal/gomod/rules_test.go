package gomod

import (
	"strings"
	"testing"
)

func TestParseVersion(t *testing.T) {
	good := []string{"v0.0.0", "v1.2.3", "v0.20261204.81632", "v0.21000101.10101", "v1.0.0-rc.1", "v1.0.0-RC1", "v2.0.0+incompatible",
		"v1.0.0-0.20260101120000-abcdefabcdef", "v1.0.0-alpha-1.x", "v10.20.30-0a"}
	for _, text := range good {
		if v, ok := ParseVersion(text); !ok || v.Text != text {
			t.Errorf("%q must be canonical", text)
		}
	}
	bad := []string{"", "1.0.0", "v1.0", "v1", "v1.0.0+build", "v1.0.0-", "master", "v1.0.0-rc..1", "v01.0.0", "v1.0.0-01",
		"v0.20261204.081632", "v1.0.0+incompatible.1", "v1.0.0 ", "V1.0.0", "v1.0.0-rc_1", "v0.0." + strings.Repeat("1", 130)}
	for _, text := range bad {
		if _, ok := ParseVersion(text); ok {
			t.Errorf("%q must not be canonical", text)
		}
	}
}

func TestVersionKinds(t *testing.T) {
	for text, want := range map[string][2]bool{ // pseudo, pre-release
		"v1.0.0":                               {false, false},
		"v0.20261204.81632":                    {false, false},
		"v1.0.0-rc.1":                          {false, true},
		"v0.0.0-20260101120000-abcdefabcdef":   {true, true},
		"v1.2.4-0.20260101120000-abcdefabcdef": {true, true},
		"v1.2.3-pre.0.20260101120000-abcdef12": {true, true},
		"v2.0.0+incompatible":                  {false, false},
	} {
		v, ok := ParseVersion(text)
		if !ok || v.IsPseudo() != want[0] || v.IsPrerelease() != want[1] || v.Released() != (!want[0] && !want[1]) {
			t.Errorf("%s: pseudo %v, pre-release %v (ok %v)", text, v.IsPseudo(), v.IsPrerelease(), ok)
		}
	}
}

func TestVersionOrder(t *testing.T) {
	// Each version is above the one before it.
	rising := []string{"v0.0.1", "v0.20261128.112701", "v0.20261204.81632", "v0.20261205.1-rc.1", "v0.20261205.1",
		"v1.0.0-1", "v1.0.0-2", "v1.0.0-10", "v1.0.0-10.1", "v1.0.0-A", "v1.0.0-a", "v1.0.0-a.1", "v1.0.0-b", "v1.0.0",
		"v1.0.1", "v1.1.0", "v2.0.0", "v10.0.0", "v99999999999999999999999.0.0"}
	for i := 1; i < len(rising); i++ {
		a, _ := ParseVersion(rising[i-1])
		b, _ := ParseVersion(rising[i])
		if a.Compare(b) >= 0 || b.Compare(a) <= 0 {
			t.Errorf("%s must be below %s", a.Text, b.Text)
		}
	}
	a, _ := ParseVersion("v2.0.0")
	b, _ := ParseVersion("v2.0.0+incompatible")
	if a.Compare(b) != 0 {
		t.Error("+incompatible must play no part in the order")
	}
}

func TestLatest(t *testing.T) {
	pick := func(texts ...string) string {
		var vs []Version
		for _, text := range texts {
			v, ok := ParseVersion(text)
			if !ok {
				t.Fatalf("%s is not canonical", text)
			}
			vs = append(vs, v)
		}
		best, ok := Latest(vs)
		if !ok {
			return ""
		}
		return best.Text
	}
	const pseudo, pseudo2 = "v0.0.0-20260101120000-abcdefabcdef", "v9.0.0-0.20260101120000-abcdefabcdef"
	for want, got := range map[string]string{
		"":            pick(),
		"v1.2.0":      pick("v1.0.0", "v1.2.0", "v1.3.0-rc.1", pseudo2),
		"v1.3.0-rc.1": pick("v1.3.0-rc.1", "v1.3.0-beta", pseudo2),
		pseudo2:       pick(pseudo, pseudo2),
	} {
		if got != want {
			t.Errorf("latest: got %q, want %q", got, want)
		}
	}
}

func TestEscape(t *testing.T) {
	for decoded, escaped := range map[string]string{
		"github.com/BurntSushi/toml": "github.com/!burnt!sushi/toml",
		"v1.0.0-RC1":                 "v1.0.0-!r!c1",
		"example.com/m":              "example.com/m",
	} {
		if got := Escape(decoded); got != escaped {
			t.Errorf("Escape(%q) = %q", decoded, got)
		}
		if got, ok := Unescape(escaped); !ok || got != decoded {
			t.Errorf("Unescape(%q) = %q, %v", escaped, got, ok)
		}
	}
	for _, bad := range []string{"example.com/M", "example.com/m!", "example.com/!1", "example.com/!!a", "example.com/!A"} {
		if _, ok := Unescape(bad); ok {
			t.Errorf("Unescape(%q) must fail", bad)
		}
	}
}

func TestCheckModulePath(t *testing.T) {
	for path, want := range map[string]string{
		"example.com/m":                    "",
		"example.com/BurntSushi/x_y~z":     "",
		"example.com/m/v2":                 "",
		"example.com/mv2":                  "",
		"example.com":                      "",
		"":                                 "empty module path",
		strings.Repeat("a", 1021) + ".com": "module path longer than 1024 characters",
		"/example.com/m":                   "leading or trailing slash",
		"example.com/m/":                   "leading or trailing slash",
		"example.com//m":                   "empty path element in element ''",
		"example.com/../m":                 "dot path element in element '..'",
		"example.com/.m":                   "leading or trailing dot in element '.m'",
		"example.com/m.":                   "leading or trailing dot in element 'm.'",
		"example.com/m@x":                  "invalid character '@' in element 'm@x'",
		"example.com/a b":                  "invalid character ' ' in element 'a b'",
		"example/m":                        "the first path element 'example' has no dot; it must be a host name",
		"-example.com/m":                   "the first path element '-example.com' starts with a dash",
		"Example.com/m":                    "the first path element 'Example.com' may hold only a-z, 0-9, '.' and '-'",
		"exa_mple.com/m":                   "the first path element 'exa_mple.com' may hold only a-z, 0-9, '.' and '-'",
		"example.com/m/v1":                 "invalid major version suffix (must be /v2 or higher, no leading zero)",
		"example.com/m/v0":                 "invalid major version suffix (must be /v2 or higher, no leading zero)",
		"example.com/m/v02":                "invalid major version suffix (must be /v2 or higher, no leading zero)",
		"example.com/m/v99999999999":       "invalid major version suffix (must be /v2 or higher, no leading zero)",
	} {
		if got := CheckModulePath(path); got != want {
			t.Errorf("CheckModulePath(%.40q) = %q, want %q", path, got, want)
		}
	}
}

func TestIsUnder(t *testing.T) {
	for _, c := range []struct {
		path, prefix string
		want         bool
	}{
		{"qits.example.org", "qits.example.org", true},
		{"qits.example.org/x", "qits.example.org", true},
		{"qits.example.org/x", "qits.example.org/", true},
		{"qits.example.org.evil/x", "qits.example.org", false},
		{"qits.example.org/x", "", false},
		{"qits.example.org/x", "  ", false},
	} {
		if got := isUnder(c.path, c.prefix); got != c.want {
			t.Errorf("isUnder(%q, %q) = %v", c.path, c.prefix, got)
		}
	}
}

func TestCheckAgainst(t *testing.T) {
	for _, c := range []struct{ module, version, want string }{
		{"example.com/m", "v0.1.0", ""},
		{"example.com/m", "v1.9.9", ""},
		{"example.com/m", "v2.0.0", "version v2.0.0 has major version 2 but the module path has no /v2 suffix"},
		{"example.com/m", "v2.0.0+incompatible", ""},
		{"example.com/m", "v1.0.0+incompatible", "+incompatible is only for major version 2 or higher"},
		{"example.com/m/v2", "v2.1.0+incompatible", "+incompatible is not allowed on a module path with a /v2 suffix"},
		{"example.com/m/v2", "v3.0.0", "version v3.0.0 does not match the module path's /v2 suffix"},
		{"example.com/m/v2", "v1.0.0", "version v1.0.0 does not match the module path's /v2 suffix"},
		{"example.com/m/v2", "v2.0.1", ""},
	} {
		v, _ := ParseVersion(c.version)
		if got := v.checkAgainst(c.module); got != c.want {
			t.Errorf("%s@%s: %q, want %q", c.module, c.version, got, c.want)
		}
	}
}

func TestParseTail(t *testing.T) {
	for tail, want := range map[string]request{
		"example.com/m/@v/list":            {kindList, "example.com/m", ""},
		"example.com/m/@latest":            {kindLatest, "example.com/m", ""},
		"example.com/m/@v/v1.0.0.info":     {KindInfo, "example.com/m", "v1.0.0"},
		"example.com/m/@v/v1.0.0.mod":      {KindMod, "example.com/m", "v1.0.0"},
		"example.com/m/@v/v1.0.0.zip":      {KindZip, "example.com/m", "v1.0.0"},
		"a/@v/b/@v/v1.0.0.zip":             {KindZip, "a/@v/b", "v1.0.0"},
		"example.com/m/@v/master.info":     {KindInfo, "example.com/m", "master"},
		"sumdb/sum.golang.org/supported":   {kindSumdb, "sum.golang.org", "supported"},
		"sumdb/sum.golang.org/lookup/a@v1": {kindSumdb, "sum.golang.org", "lookup/a@v1"},
	} {
		if got, ok := parseTail(tail); !ok || got != want {
			t.Errorf("parseTail(%q) = %+v, %v", tail, got, ok)
		}
	}
	for _, tail := range []string{"", "example.com/m", "example.com/m/@v/", "example.com/m/@v/.zip", "example.com/m/@v/v1.0.0.tar",
		"@v/list", "/@v/list", "/@latest", "sumdb/sum.golang.org", "sumdb/sum.golang.org/", "sumdb//x", "example.com/m/@v/list/x"} {
		if got, ok := parseTail(tail); ok {
			t.Errorf("parseTail(%q) = %+v, must name no request", tail, got)
		}
	}
}

func TestModuleDirective(t *testing.T) {
	for goMod, want := range map[string]string{
		"module example.com/m\n\ngo 1.24\n":             "example.com/m",
		"// a comment\nmodule\texample.com/m // x\n":    "example.com/m",
		"module \"example.com/m\"\n":                    "example.com/m",
		"module `example.com/m`\n":                      "example.com/m",
		"module (\n\n\texample.com/m\n)\n":              "example.com/m",
		"go 1.24\nmodule example.com/a\nmodule other\n": "example.com/a",
		"module example.com/m\r\n":                      "example.com/m",
	} {
		if got, ok := moduleDirective([]byte(goMod)); !ok || got != want {
			t.Errorf("moduleDirective(%q) = %q, %v", goMod, got, ok)
		}
	}
	for _, goMod := range []string{"", "go 1.24\n", "modulex example.com/m\n", "// module example.com/m\n", "module (\n)\n"} {
		if got, ok := moduleDirective([]byte(goMod)); ok {
			t.Errorf("moduleDirective(%q) = %q, must find none", goMod, got)
		}
	}
}

func TestOffsetDateTime(t *testing.T) {
	for text, want := range map[string]bool{
		"2026-11-28T11:27:01Z":           true,
		"2026-11-28T11:27:01.123456789Z": true,
		"2026-11-28T11:27:01+01:00":      true,
		"2026-11-28T11:27Z":              true,
		"2026-11-28T11:27:01":            false,
		"2026-11-28":                     false,
		"null":                           false,
		"":                               false,
	} {
		if got := offsetDateTime(text); got != want {
			t.Errorf("offsetDateTime(%q) = %v", text, got)
		}
	}
}

func TestParseRequirements(t *testing.T) {
	got, err := ParseRequirements([]byte("module example.com/m\n\ngo 1.24\n\nrequire example.com/a v1.0.0\n\nrequire (\n\texample.com/B v0.20261204.81632 // indirect\n\texample.com/c/v2 v2.1.0\n)\n\nreplace example.com/a => ../a\n"))
	want := []Coordinate{{"example.com/a", "v1.0.0"}, {"example.com/B", "v0.20261204.81632"}, {"example.com/c/v2", "v2.1.0"}}
	if err != nil || len(got) != len(want) {
		t.Fatalf("requirements: %v %v", got, err)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("requirement %d: %v, want %v", i, got[i], want[i])
		}
	}
	for _, bad := range []string{"module example.com/m\nrequire example.com/a\n", "module example.com/m\nnonsense x\n", "module example.com/m\nrequire (\n", "module example.com/m\nrequire example.com/a master\n"} {
		if _, err := ParseRequirements([]byte(bad)); err == nil {
			t.Errorf("%q must not parse", bad)
		}
	}
}
