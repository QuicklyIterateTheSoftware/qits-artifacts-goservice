package gogc

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/gomod"
)

func names(requires []gomod.Coordinate) []string {
	out := []string{}
	for _, r := range requires {
		out = append(out, r.Module+" "+r.Version)
	}
	return out
}

// bom and lineSeparator are written as bytes, so that no editor changes them.
const (
	bom           = "\xEF\xBB\xBF"
	lineSeparator = "\xE2\x80\xA8"
)

// The three readers of a go.mod, for the cases below.
const (
	accepts = iota // reads the requirements in want
	refuses
)

// TestReaders ports the parser cases of GoKeepClosureTest
// (bothRequireFormsParseAndCommentsAndQuotesAreDropped, aBackquotedRequireIsRead,
// aQuotedRequireIsDecodedWithGosEscapes, anythingNotFullyUnderstoodIsRefused)
// and holds each of them against all three readers: the port of the Java
// reader, the Go family's reader (modfile), and Requires, which the closure
// uses. Requires must refuse whenever one of the two refuses.
func TestReaders(t *testing.T) {
	both := "module qits.example.org/app // the app\n\ngo 1.22\n\n" +
		"require qits.example.org/one v0.20260101.1\n" +
		"require \"qits.example.org/two\" v0.20260201.1\n" +
		"require (\n\tqits.example.org/three v0.20260301.1 // indirect\n\tgolang.org/x/mod v0.17.0\n)\n" +
		"replace qits.example.org/one => ../one\n" +
		"exclude (\n\tqits.example.org/one v0.20250101.1\n)\n"
	raw := []string{"qits.example.org/raw v0.20260101.1"}
	x := []string{"qits.example.org/x v1.0.0"}
	for _, c := range []struct {
		name, goMod  string
		java, family int
		want         []string
	}{
		// bothRequireFormsParseAndCommentsAndQuotesAreDropped
		{"both forms, comments, quotes", both, accepts, accepts, []string{
			"qits.example.org/one v0.20260101.1", "qits.example.org/two v0.20260201.1",
			"qits.example.org/three v0.20260301.1", "golang.org/x/mod v0.17.0"}},
		// aBackquotedRequireIsRead. The Java reader reads a raw string;
		// modfile refuses one, so the closure refuses the file (and keeps).
		{"a raw string in a block", "require (\n\t`qits.example.org/raw` `v0.20260101.1`\n)\n", accepts, refuses, raw},
		{"a raw string on a line", "require `qits.example.org/raw` v0.20260101.1\n", accepts, refuses, raw},
		// aQuotedRequireIsDecodedWithGosEscapes
		{"Go escapes", "require \"\\x71its.example.org\\x2fesc\" \"v0.20260101.1\" // indirect\n", accepts, accepts,
			[]string{"qits.example.org/esc v0.20260101.1"}},
		{"a // inside a string is no comment", "require \"qits.example.org/a//b\" v1.0.0\n", refuses, refuses, nil},
		// anythingNotFullyUnderstoodIsRefused, in the Java order
		{"three tokens", "require a b c\n", refuses, refuses, nil},
		{"an open block", "require (\nqits.example.org/x v1.0.0\n", refuses, refuses, nil},
		// modfile reads v1.0 as v1.0.0. The Java reader refuses, so Requires does.
		{"a short version", "require qits.example.org/x v1.0\n", refuses, accepts, x},
		{"a leading zero", "require qits.example.org/x v01.0.0\n", refuses, refuses, nil},
		{"an @ in the path", "require qits.example.org/x@v1 v1.0.0\n", refuses, refuses, nil},
		{"an open quoted string", "require \"qits.example.org/x v1.0.0\n", refuses, refuses, nil},
		{"an open raw string", "require `qits.example.org/x v1.0.0\n", refuses, refuses, nil},
		{"an unknown escape", "require \"qits.example.org/\\q\" v1.0.0\n", refuses, refuses, nil},
		{"a block on one line", "require ( qits.example.org/x v1.0.0 )\n", refuses, refuses, nil},
		{"four tokens in a block", "require (\n\tqits.example.org/x v1.0.0\n\tretract v1.0.0 v1.0.1 v1.0.2\n)\n", refuses, refuses, nil},
		{"three tokens in a block", "require (\n\tfrobnicate qits.example.org/x v1.0.0\n)\n", refuses, refuses, nil},
		{"an unknown verb with arguments", "requires qits.example.org/x v1.0.0\n", refuses, refuses, nil},
		{"an unknown verb", "frobnicate\n", refuses, refuses, nil},
		// aGoModTheParserRefusesMakesTheWalkIncomplete uses this file.
		{"a path with no host and a bad version", "module a\nrequire `b` garbage\n", refuses, refuses, nil},

		// Not in the Java test: where the two readers differ. One refusal is enough.
		{"an empty file", "", accepts, accepts, []string{}},
		{"an empty block on one line", "require ()\n", refuses, accepts, []string{}},
		{"a major version the path does not carry", "require qits.example.org/x v2.0.0\n", accepts, refuses, []string{"qits.example.org/x v2.0.0"}},
		{"+incompatible", "require qits.example.org/x v2.0.0+incompatible\n", accepts, accepts, []string{"qits.example.org/x v2.0.0+incompatible"}},
		{"two module lines", "module x.org/a\nmodule x.org/b\n", accepts, refuses, []string{}},
		{"a go line that is no version", "go banana\nrequire qits.example.org/x v1.0.0\n", accepts, refuses, x},
		{"a toolchain line that is no version", "toolchain banana\n", accepts, refuses, []string{}},
		{"a Unicode line separator", "require qits.example.org/x v1.0.0" + lineSeparator + "require qits.example.org/y v1.0.0\n", accepts, refuses,
			[]string{"qits.example.org/x v1.0.0", "qits.example.org/y v1.0.0"}},
		{"a lone carriage return", "require qits.example.org/x v1.0.0\rrequire qits.example.org/y v1.0.0\n", accepts, refuses,
			[]string{"qits.example.org/x v1.0.0", "qits.example.org/y v1.0.0"}},
		{"a form feed", "require qits.example.org/x v1.0.0\frequire qits.example.org/y v1.0.0\n", accepts, refuses,
			[]string{"qits.example.org/x v1.0.0", "qits.example.org/y v1.0.0"}},
		{"a byte order mark", bom + "require qits.example.org/x v1.0.0\n", accepts, refuses, x},
		{"an octal escape", "require \"qits.example.org/\\170\" v1.0.0\n", accepts, accepts, x},
		{"a Unicode escape", "require \"qits.example.org/\\u0078\" v1.0.0\n", accepts, accepts, x},
		{"Windows line ends", "require qits.example.org/x v1.0.0\r\nrequire qits.example.org/y v1.0.0\r\n", accepts, accepts,
			[]string{"qits.example.org/x v1.0.0", "qits.example.org/y v1.0.0"}},
		{"the other directives", "module x.org/a\ngo 1.24\ntoolchain go1.24.1\ngodebug default=go1.21\ntool x.org/a/cmd/x\nignore ./vendor\n" +
			"retract (\n\tv1.0.0 // why\n\t[v1.1.0, v1.2.0]\n)\nreplace x.org/b => x.org/c v1.2.0\nexclude x.org/b v1.0.0\n", accepts, accepts, []string{}},
		{"a pseudo-version and a pre-release", "require (\n\tqits.example.org/x v0.0.0-20191109021931-daa7c04131f5\n\tqits.example.org/y v1.0.0-rc.1\n)\n", accepts, accepts,
			[]string{"qits.example.org/x v0.0.0-20191109021931-daa7c04131f5", "qits.example.org/y v1.0.0-rc.1"}},
		{"a block comment", "require qits.example.org/x v1.0.0 /* c */\n", refuses, refuses, nil},
		{"a closing parenthesis alone", "require qits.example.org/x v1.0.0\n)\n", refuses, refuses, nil},
		{"a parenthesis inside a string", "replace x.org/a => \"(\"\n", refuses, refuses, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			byJava, errJava := javaRequires(c.goMod)
			byFamily, errFamily := gomod.ParseRequirements([]byte(c.goMod))
			check := func(reader string, mode int, got []gomod.Coordinate, err error) {
				t.Helper()
				if mode == refuses {
					if err == nil {
						t.Errorf("%s reads %v, want a refusal", reader, names(got))
					}
					return
				}
				if err != nil || !reflect.DeepEqual(names(got), c.want) {
					t.Errorf("%s: %v, %v; want %v", reader, names(got), err, c.want)
				}
			}
			check("the Java reader", c.java, byJava, errJava)
			check("the Go family's reader", c.family, byFamily, errFamily)

			got, err := Requires([]byte(c.goMod))
			if c.java == refuses || c.family == refuses {
				if err == nil {
					t.Fatalf("Requires reads %v, but one reader refuses the file", names(got))
				}
				if strings.HasPrefix(err.Error(), "its go.mod") {
					t.Errorf("the detail repeats the reason: %q", err)
				}
				// The closure turns the refusal into a gap, never into "no requirements".
				_, gap := from([]string{"a@v1.0.0"}, []string{"a@v1.0.0"}, DocumentsFunc(func(string) ([]byte, bool, error) {
					return []byte(c.goMod), true, nil
				}))
				if gap == nil || gap.Identity != "a@v1.0.0" || gap.Reason != "its go.mod does not parse: "+err.Error() {
					t.Errorf("gap = %+v", gap)
				}
				return
			}
			if err != nil || !reflect.DeepEqual(names(got), c.want) {
				t.Errorf("Requires: %v, %v; want %v", names(got), err, c.want)
			}
		})
	}
}

// The error texts of the Java reader, letter for letter.
func TestJavaReaderSentences(t *testing.T) {
	for goMod, want := range map[string]string{
		"module a\nrequire a b c\n":                         "line 2: a require is not <module> <version>: [a, b, c]",
		"require (\nqits.example.org/x v1.0.0\n":            "a require block is not closed",
		"require qits.example.org/x v1.0\n":                 "line 1: 'v1.0' is not a canonical semantic version",
		"require b v1.0.0\n":                                "line 1: invalid module path 'b': the first path element 'b' has no dot; it must be a host name",
		"require \"qits.example.org/x v1.0.0\n":             "line 1: a quoted string is not closed",
		"require `qits.example.org/x v1.0.0\n":              "line 1: a raw string is not closed",
		"require \"qits.example.org/\\q\" v1.0.0\n":         "line 1: unknown escape \\q",
		"require \"qits.example.org/\\9\" v1.0.0\n":         "line 1: unknown escape \\9",
		"require \"qits.example.org/\\18a\" v1.0.0\n":       "line 1: a bad octal escape",
		"require \"qits.example.org/\\777\" v1.0.0\n":       "line 1: a bad octal escape",
		"require \"qits.example.org/\\xZZ\" v1.0.0\n":       "line 1: a bad hex escape",
		"require \"qits.example.org/\\x7":                   "line 1: a short hex escape",
		"require \"qits.example.org/\\UFFFFFFFF\" v1.0.0\n": "line 1: an escape outside Unicode",
		"require \"qits.example.org/\\uD800\" v1.0.0\n":     "line 1: an escape outside Unicode",
		"require ( qits.example.org/x v1.0.0 )\n":           "line 1: a parenthesis this does not read",
		"require (\n\tqits.example.org/x v1.0.0 )\n)\n":     "line 2: a parenthesis inside a block",
		"\n\nrequires qits.example.org/x v1.0.0\n":          "line 3: unknown directive 'requires'",
		"require qits.example.org/x\x01y v1.0.0\n":          "line 1: a control character",
		"go 1.22\rrequire qits.example.org/x@v1 v1.0.0\n":   "line 2: invalid module path 'qits.example.org/x@v1': invalid character '@' in element 'x@v1'",
		"go 1.22\r\nrequire qits.example.org/x v01.0.0\r\n": "line 2: 'v01.0.0' is not a canonical semantic version",
	} {
		if _, err := javaRequires(goMod); err == nil || err.Error() != want {
			t.Errorf("%q: %v, want %q", goMod, err, want)
		}
	}
}

func docs(mods map[string]string) Documents {
	return DocumentsFunc(func(identity string) ([]byte, bool, error) {
		mod, ok := mods[identity]
		return []byte(mod), ok, nil
	})
}

// GoKeepClosureTest.theWalkFollowsHostedRequirementsToAFixpointAndIgnoresTheRest
func TestWalkFollowsHostedRequirementsToAFixpoint(t *testing.T) {
	mods := map[string]string{
		"x.org/a@v1.0.0": "module x.org/a\nrequire x.org/b v1.0.0\nrequire golang.org/x/mod v0.17.0\n",
		"x.org/b@v1.0.0": "module x.org/b\nrequire x.org/c v1.0.0\n",
		"x.org/c@v1.0.0": "module x.org/c\nrequire x.org/a v1.0.0\n",
	}
	reached, gap := from([]string{"x.org/a@v1.0.0"},
		[]string{"x.org/a@v1.0.0", "x.org/b@v1.0.0", "x.org/c@v1.0.0", "x.org/d@v1.0.0"}, docs(mods))
	want := map[string]string{
		"x.org/b@v1.0.0": "required by the go.mod of x.org/a@v1.0.0, which is kept",
		"x.org/c@v1.0.0": "required by the go.mod of x.org/b@v1.0.0, which is kept",
	}
	if gap != nil || !reflect.DeepEqual(reached, want) {
		t.Errorf("reached %v, gap %+v", reached, gap)
	}
}

// GoKeepClosureTest.aReachedVersionWithoutAGoModMakesTheWalkIncomplete
func TestVersionWithoutGoModMakesTheWalkIncomplete(t *testing.T) {
	_, gap := from([]string{"a@v1.0.0"}, []string{"a@v1.0.0"}, docs(nil))
	if gap == nil || *gap != (Incomplete{"a@v1.0.0", "it has no stored go.mod"}) {
		t.Errorf("gap = %+v", gap)
	}
}

// GoKeepClosureTest.aGoModTheParserRefusesMakesTheWalkIncomplete
func TestRefusedGoModMakesTheWalkIncomplete(t *testing.T) {
	_, gap := from([]string{"a@v1.0.0"}, []string{"a@v1.0.0"}, docs(map[string]string{"a@v1.0.0": "module a\nrequire `b` garbage\n"}))
	if gap == nil || gap.Identity != "a@v1.0.0" || !strings.HasPrefix(gap.Reason, "its go.mod does not parse: line 2: ") {
		t.Errorf("gap = %+v", gap)
	}
}

// What the Java test does not say, and the rules of 17.3.3 do.
func TestWalkRules(t *testing.T) {
	t.Run("a go.mod that cannot be read is a gap", func(t *testing.T) {
		_, gap := from([]string{"a@v1.0.0"}, []string{"a@v1.0.0"}, DocumentsFunc(func(string) ([]byte, bool, error) {
			return nil, true, errors.New("disk on fire")
		}))
		if gap == nil || *gap != (Incomplete{"a@v1.0.0", "its go.mod could not be read: disk on fire"}) {
			t.Errorf("gap = %+v", gap)
		}
	})
	t.Run("a gap deep in the walk names the version it is at", func(t *testing.T) {
		_, gap := from([]string{"x.org/a@v1.0.0"}, []string{"x.org/a@v1.0.0", "x.org/b@v1.0.0"},
			docs(map[string]string{"x.org/a@v1.0.0": "require x.org/b v1.0.0 // indirect\n"}))
		if gap == nil || *gap != (Incomplete{"x.org/b@v1.0.0", "it has no stored go.mod"}) {
			t.Errorf("gap = %+v", gap)
		}
	})
	t.Run("a seed is never reached, and a seed that is not hosted is not read", func(t *testing.T) {
		mods := map[string]string{
			"x.org/a@v1.0.0": "require x.org/b v1.0.0\n",
			"x.org/b@v1.0.0": "require x.org/a v1.0.0\nrequire x.org/c v1.0.0\n",
			"x.org/c@v1.0.0": "",
		}
		reached, gap := from([]string{"x.org/a@v1.0.0", "x.org/b@v1.0.0", "x.org/gone@v1.0.0"},
			[]string{"x.org/a@v1.0.0", "x.org/b@v1.0.0", "x.org/c@v1.0.0"}, docs(mods))
		want := map[string]string{"x.org/c@v1.0.0": "required by the go.mod of x.org/b@v1.0.0, which is kept"}
		if gap != nil || !reflect.DeepEqual(reached, want) {
			t.Errorf("reached %v, gap %+v", reached, gap)
		}
	})
	t.Run("only the exact version is an edge, and an indirect requirement counts", func(t *testing.T) {
		mods := map[string]string{
			"x.org/a@v1.0.0": "require (\n\tx.org/b v1.1.0 // indirect\n\tx.org/c v1.0.0\n)\nreplace x.org/b => x.org/d v1.0.0\nexclude x.org/b v1.2.0\n",
			"x.org/b@v1.1.0": "",
		}
		reached, gap := from([]string{"x.org/a@v1.0.0"},
			[]string{"x.org/a@v1.0.0", "x.org/b@v1.0.0", "x.org/b@v1.1.0", "x.org/b@v1.2.0", "x.org/d@v1.0.0"}, docs(mods))
		want := map[string]string{"x.org/b@v1.1.0": "required by the go.mod of x.org/a@v1.0.0, which is kept"}
		if gap != nil || !reflect.DeepEqual(reached, want) {
			t.Errorf("reached %v, gap %+v", reached, gap)
		}
	})
	t.Run("no seeds reach nothing and read nothing", func(t *testing.T) {
		reached, gap := from(nil, []string{"x.org/a@v1.0.0"}, docs(nil))
		if gap != nil || len(reached) != 0 {
			t.Errorf("reached %v, gap %+v", reached, gap)
		}
	})
}

// from is From with its first broken version, as the adapter fails closed on.
func from(seeds, hosted []string, documents Documents) (map[string]string, *Incomplete) {
	reached, broken := From(seeds, hosted, documents)
	if len(broken) == 0 {
		return reached, nil
	}
	return reached, &broken[0]
}

func TestClosureGoesOnPastABrokenVersion(t *testing.T) {
	// a is broken; b still walks and reaches c; d is broken too. Both are
	// named, so one run's warnings name every broken version.
	_, broken := From([]string{"x.org/a@v1.0.0", "x.org/b@v1.0.0"},
		[]string{"x.org/a@v1.0.0", "x.org/b@v1.0.0", "x.org/c@v1.0.0", "x.org/d@v1.0.0"},
		docs(map[string]string{
			"x.org/b@v1.0.0": "module x.org/b\nrequire x.org/c v1.0.0\n",
			"x.org/c@v1.0.0": "module x.org/c\nrequire x.org/d v1.0.0\n",
		}))
	want := []Incomplete{{"x.org/a@v1.0.0", "it has no stored go.mod"}, {"x.org/d@v1.0.0", "it has no stored go.mod"}}
	if !reflect.DeepEqual(broken, want) {
		t.Errorf("broken %+v", broken)
	}
}

func TestProbe(t *testing.T) {
	if got := Probe(docs(nil), "a@v1.0.0"); got != "" {
		t.Errorf("an absent go.mod is not broken: %q", got)
	}
	failing := DocumentsFunc(func(string) ([]byte, bool, error) { return nil, true, errors.New("disk on fire") })
	if got := Probe(failing, "a@v1.0.0"); got != "its go.mod could not be read: disk on fire" {
		t.Errorf("%q", got)
	}
	if got := Probe(docs(map[string]string{"a@v1.0.0": "module a\n"}), "a@v1.0.0"); got != "" {
		t.Errorf("%q", got)
	}
}
