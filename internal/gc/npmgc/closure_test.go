package npmgc

import (
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/npm"
)

// The walk over a registry in memory: a port of NpmKeepClosureTest. The
// closure reads a store only through Documents, and a map of texts is one.

type memory struct {
	manifests, sboms, tags map[string]string
	unreadable             map[string]bool
	hosted                 []string
}

func newMemory() *memory {
	return &memory{manifests: map[string]string{}, sboms: map[string]string{}, tags: map[string]string{}, unreadable: map[string]bool{}}
}

func (m *memory) Manifest(coordinate string) ([]byte, error) {
	if m.unreadable[coordinate] {
		return nil, errors.New("java.io.IOException: blob gone")
	}
	if text, ok := m.manifests[coordinate]; ok {
		return []byte(text), nil
	}
	return nil, nil
}

func (m *memory) SBOM(coordinate string) ([]byte, error) {
	if text, ok := m.sboms[coordinate]; ok {
		return []byte(text), nil
	}
	return nil, nil
}

func (m *memory) DistTag(packageName, tag string) (string, bool) {
	v, ok := m.tags[packageName+" "+tag]
	return v, ok
}

func (m *memory) host(coordinates ...string) { m.hosted = append(m.hosted, coordinates...) }

// manifest stores a manifest with one field of name, spec pairs, or an
// empty one.
func (m *memory) manifest(coordinate string, fieldAndPairs ...string) {
	if len(fieldAndPairs) == 0 {
		m.manifests[coordinate] = `{"name":"` + packagePart(coordinate) + `"}`
		return
	}
	var entries []string
	for i := 1; i < len(fieldAndPairs); i += 2 {
		entries = append(entries, `"`+fieldAndPairs[i]+`":"`+fieldAndPairs[i+1]+`"`)
	}
	m.manifests[coordinate] = `{"` + fieldAndPairs[0] + `":{` + strings.Join(entries, ",") + `}}`
}

func (m *memory) closed(t *testing.T, seeds ...string) map[string]string {
	t.Helper()
	result, gap := Closure(seeds, m.hosted, m)
	if gap != nil {
		t.Fatalf("incomplete: %+v", *gap)
	}
	if len(result.Broken) > 0 {
		t.Fatalf("broken: %+v", result.Broken)
	}
	return result.Reached
}

// incomplete is the first version the walk could not read: the stop of a
// walk past its limit, or else the first broken version.
func (m *memory) incomplete(t *testing.T, seeds ...string) Incomplete {
	t.Helper()
	result, gap := Closure(seeds, m.hosted, m)
	if gap != nil {
		if result.Reached != nil {
			t.Errorf("a stopped walk answered a partial closure: %v", result.Reached)
		}
		return *gap
	}
	if len(result.Broken) == 0 {
		t.Fatalf("closed: %v", result.Reached)
	}
	return result.Broken[0]
}

func dependency(coordinate string) string { return "a dependency of " + coordinate + ", which is kept" }

func keysOf(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func same(t *testing.T, what string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s:\n got  %v\n want %v", what, got, want)
	}
}

func TestClosureWalk(t *testing.T) {
	// theWalkRunsToAFixpointAcrossTwoHopsAndNamesEachReferrer
	t.Run("two hops, each names its referrer", func(t *testing.T) {
		m := newMemory()
		m.host("@qits/app@1.0.0", "@qits/lib@1.0.0", "@qits/deep@1.0.0", "@qits/deep@0.9.0")
		m.manifest("@qits/app@1.0.0", "dependencies", "@qits/lib", "1.0.0")
		m.manifest("@qits/lib@1.0.0", "dependencies", "@qits/deep", "1.0.0")
		m.manifest("@qits/deep@1.0.0")
		m.manifest("@qits/deep@0.9.0")
		same(t, "reached", m.closed(t, "@qits/app@1.0.0"), map[string]string{
			"@qits/lib@1.0.0":  dependency("@qits/app@1.0.0"),
			"@qits/deep@1.0.0": dependency("@qits/lib@1.0.0"),
		})
	})
	// aCycleTerminatesAndBothSidesAreReached
	t.Run("a cycle ends and both sides are reached", func(t *testing.T) {
		m := newMemory()
		m.host("@qits/a@1.0.0", "@qits/b@1.0.0")
		m.manifest("@qits/a@1.0.0", "dependencies", "@qits/b", "1.0.0")
		m.manifest("@qits/b@1.0.0", "dependencies", "@qits/a", "^1.0.0")
		same(t, "reached", m.closed(t, "@qits/a@1.0.0"), map[string]string{
			"@qits/b@1.0.0": dependency("@qits/a@1.0.0"),
			"@qits/a@1.0.0": dependency("@qits/b@1.0.0"),
		})
	})
	// aCaretRangeResolvesToTheHighestHostedMatchAndNothingElse
	t.Run("a caret range takes the highest stored match only", func(t *testing.T) {
		m := newMemory()
		m.host("@qits/app@1.0.0", "@qits/ui@2026.801.63140", "@qits/ui@2026.904.202810", "@qits/ui@2027.101.1", "@qits/ui@2026.905.1-main.gabc1234")
		m.manifest("@qits/app@1.0.0", "dependencies", "@qits/ui", "^2026.801.63140")
		for _, v := range []string{"2026.801.63140", "2026.904.202810", "2027.101.1", "2026.905.1-main.gabc1234"} {
			m.manifest("@qits/ui@" + v)
		}
		// Not the next major, and not a prerelease the range does not name.
		same(t, "reached", keysOf(m.closed(t, "@qits/app@1.0.0")), []string{"@qits/ui@2026.904.202810"})
	})
	// aTildeRangeStaysInsideItsMinorAndAnExactVersionPicksItself
	t.Run("a tilde range stays in its minor, an exact version takes itself", func(t *testing.T) {
		m := newMemory()
		m.host("@qits/app@1.0.0", "@qits/t@1.2.3", "@qits/t@1.2.9", "@qits/t@1.3.0", "@qits/e@1.0.0", "@qits/e@1.5.0")
		m.manifest("@qits/app@1.0.0", "dependencies", "@qits/t", "~1.2.3", "@qits/e", "1.0.0")
		for _, c := range m.hosted[1:] {
			m.manifest(c)
		}
		same(t, "reached", keysOf(m.closed(t, "@qits/app@1.0.0")), []string{"@qits/e@1.0.0", "@qits/t@1.2.9"})
	})
	// aPeerAndAnOptionalDependencyAreFollowedAndADevDependencyIsNot
	t.Run("peer and optional are followed, dev is not", func(t *testing.T) {
		m := newMemory()
		m.host("@qits/app@1.0.0", "@qits/peer@1.0.0", "@qits/opt@1.0.0", "@qits/dev@1.0.0", "@qits/bundled@1.0.0")
		m.manifests["@qits/app@1.0.0"] = `{"peerDependencies":{"@qits/peer":">=1.0.0 <2"},` +
			`"optionalDependencies":{"@qits/opt":"1.x"},"devDependencies":{"@qits/dev":"1.0.0"},` +
			`"bundledDependencies":["@qits/bundled"],"bundleDependencies":{"@qits/bundled":"1.0.0"},` +
			`"peerDependenciesMeta":{"@qits/bundled":"1.0.0"},"overrides":{"@qits/bundled":"1.0.0"},"resolutions":{"@qits/bundled":"1.0.0"}}`
		for _, c := range m.hosted[1:] {
			m.manifest(c)
		}
		same(t, "reached", m.closed(t, "@qits/app@1.0.0"), map[string]string{
			"@qits/peer@1.0.0": "a peer dependency of @qits/app@1.0.0, which is kept",
			"@qits/opt@1.0.0":  "an optional dependency of @qits/app@1.0.0, which is kept",
		})
	})
	// anSbomPurlNamingAnExactHostedVersionIsFollowedScopeEncodedOrNot
	t.Run("an SBOM purl of an exact stored version is followed", func(t *testing.T) {
		// The range in the manifest takes the newest. The SBOM names what
		// the build locked, an older version, and that one is kept too.
		m := newMemory()
		m.host("@qits/app@1.0.0", "@qits/ui@1.0.0", "@qits/ui@1.1.0", "plain@2.0.0", "@qits/bare@1.0.0")
		m.manifest("@qits/app@1.0.0", "dependencies", "@qits/ui", "^1.0.0")
		m.sboms["@qits/app@1.0.0"] = `{"bomFormat":"CycloneDX","components":[` +
			`{"purl":"pkg:npm/%40qits/ui@1.0.0"},` +
			`{"purl":"pkg:maven/eu.wohlben.qits/x@1.0.0"},` +
			`{"purl":"pkg:npm/lodash@4.17.21"},` +
			`{"name":"@qits/ui","version":"1.1.0"},` +
			`{"purl":" pkg:npm/@qits/bare@1.0.0#sub "},` +
			`{"purl":"pkg:npm/zone.js@1.0.0","components":[{"purl":"pkg:npm/plain@2.0.0?vcs_url=x"}]}]}`
		for _, c := range m.hosted[1:] {
			m.manifest(c)
		}
		bySBOM := "named by the SBOM of @qits/app@1.0.0, which is kept"
		same(t, "reached", m.closed(t, "@qits/app@1.0.0"), map[string]string{
			"@qits/ui@1.1.0":   dependency("@qits/app@1.0.0"),
			"@qits/ui@1.0.0":   bySBOM,
			"plain@2.0.0":      bySBOM, // nested components count
			"@qits/bare@1.0.0": bySBOM, // a bare "@" scope reads the same
		})
	})
	// aDependencyOnAPackageThisStoreDoesNotHostIsIgnoredWhateverItsSpec
	t.Run("a package not stored here is ignored, whatever its spec", func(t *testing.T) {
		m := newMemory()
		m.host("@qits/app@1.0.0")
		m.manifests["@qits/app@1.0.0"] = `{"dependencies":{"rxjs":"~7.8.0","local":"file:../local","git":"github:owner/repo","odd":7,"alias":"npm:elsewhere@^1"}}`
		same(t, "reached", m.closed(t, "@qits/app@1.0.0"), map[string]string{})
	})
	// aRangeNoHostedVersionSatisfiesIsNoEdgeRatherThanAGap
	t.Run("a range no stored version satisfies is no edge and no gap", func(t *testing.T) {
		m := newMemory()
		m.host("@qits/app@1.0.0", "@qits/ui@2.0.0", "@qits/ui@nightly")
		m.manifest("@qits/app@1.0.0", "dependencies", "@qits/ui", "^1.0.0")
		m.manifest("@qits/ui@2.0.0")
		same(t, "reached", m.closed(t, "@qits/app@1.0.0"), map[string]string{})
	})
	// aDistTagSpecResolvesThroughTheTagAndAnAliasThroughItsTarget
	t.Run("a dist-tag resolves through the tag, an alias through its target", func(t *testing.T) {
		m := newMemory()
		m.host("@qits/app@1.0.0", "@qits/ui@1.0.0", "@qits/ui@1.1.0", "@qits/real@3.0.0", "@qits/real@2.0.0", "bare@1.0.0", "bare@2.0.0-rc.1")
		m.manifest("@qits/app@1.0.0", "dependencies", "@qits/ui", "latest", "alias", "npm:@qits/real@^3.0.0", "other", "npm:bare")
		m.tags["@qits/ui latest"] = "1.0.0"
		for _, c := range m.hosted[1:] {
			m.manifest(c)
		}
		// "npm:bare" has no version part: any release, so the highest one.
		same(t, "reached", keysOf(m.closed(t, "@qits/app@1.0.0")), []string{"@qits/real@3.0.0", "@qits/ui@1.0.0", "bare@1.0.0"})
	})
	t.Run("an exact match wins before the range, also for a version that is not semver", func(t *testing.T) {
		m := newMemory()
		m.host("app@1.0.0", "ui@nightly", "ui@1.0.0", "ui@latest")
		m.manifest("app@1.0.0", "dependencies", "ui", "nightly")
		m.manifest("ui@nightly", "dependencies", "ui", " latest ")
		m.manifest("ui@latest")
		m.tags["ui latest"] = "1.0.0" // not asked: ui@latest is stored under that very name
		same(t, "reached", keysOf(m.closed(t, "app@1.0.0")), []string{"ui@latest", "ui@nightly"})
	})
	t.Run("a dist-tag that names a version not stored is no edge", func(t *testing.T) {
		m := newMemory()
		m.host("app@1.0.0", "ui@1.0.0")
		m.manifest("app@1.0.0", "dependencies", "ui", "next")
		m.tags["ui next"] = "9.9.9"
		same(t, "reached", m.closed(t, "app@1.0.0"), map[string]string{})
	})
	t.Run("of two stored versions with the same precedence the first wins", func(t *testing.T) {
		m := newMemory()
		m.host("app@1.0.0", "ui@1.0.0+b", "ui@1.0.0+a")
		m.manifest("app@1.0.0", "dependencies", "ui", "^1.0.0")
		m.manifest("ui@1.0.0+b")
		same(t, "reached", keysOf(m.closed(t, "app@1.0.0")), []string{"ui@1.0.0+b"})
	})
	t.Run("the first edge names the rule, a self edge is ignored", func(t *testing.T) {
		m := newMemory()
		m.host("app@1.0.0", "ui@1.0.0")
		m.manifests["app@1.0.0"] = `{"optionalDependencies":{"ui":"1.0.0"},"dependencies":{"ui":"^1","app":"1.0.0"},"peerDependencies":null}`
		m.sboms["app@1.0.0"] = `{"components":[{"purl":"pkg:npm/ui@1.0.0"},{"purl":"pkg:npm/app@1.0.0"}]}`
		m.manifest("ui@1.0.0")
		same(t, "reached", m.closed(t, "app@1.0.0"), map[string]string{"ui@1.0.0": dependency("app@1.0.0")})
	})
	// aSeedThisStoreDoesNotHostIsIgnored
	t.Run("a seed not stored here is ignored", func(t *testing.T) {
		same(t, "reached", newMemory().closed(t, "@qits/gone@1.0.0"), map[string]string{})
	})
}

func TestClosureGaps(t *testing.T) {
	const big = "x"
	cases := []struct {
		name string
		// app@1.0.0 is the seed. manifest is its manifest ("" = none).
		manifest, sbom string
		unreadable     string
		coordinate     string
		reason         string
	}{
		// anUnreadableManifestIsIncompleteNamingTheVersion
		{"an unreadable manifest", `{"dependencies":{"lib":"1.0.0"}}`, "", "lib@1.0.0", "lib@1.0.0",
			"its manifest could not be read (java.io.IOException: blob gone)"},
		// aManifestThatIsNotJsonAndAMissingManifestAreBothIncomplete
		{"a manifest that is not JSON", `{not json`, "", "", "app@1.0.0", "its manifest does not parse as a JSON object"},
		{"no manifest", "", "", "", "app@1.0.0", "it has no manifest in this store, so its dependencies are unknown"},
		{"a manifest that is an array", `[]`, "", "", "app@1.0.0", "its manifest does not parse as a JSON object"},
		{"a manifest that is null", `null`, "", "", "app@1.0.0", "its manifest does not parse as a JSON object"},
		{"an empty manifest", ` `, "", "", "app@1.0.0", "its manifest does not parse as a JSON object"},
		{"a manifest that is not UTF-8", "{\"name\":\"\xff\"}", "", "", "app@1.0.0", "its manifest does not parse as a JSON object"},
		{"dependencies is an array", `{"dependencies":["lib"]}`, "", "", "app@1.0.0", "its manifest's dependencies is not an object"},
		{"peerDependencies is a string", `{"peerDependencies":"lib"}`, "", "", "app@1.0.0", "its manifest's peerDependencies is not an object"},
		{"optionalDependencies is a number", `{"optionalDependencies":1}`, "", "", "app@1.0.0", "its manifest's optionalDependencies is not an object"},
		{"an entry that is not a string", `{"dependencies":{"lib":{"version":"1.0.0"}}}`, "", "", "app@1.0.0", "its dependencies entry for lib is not a string"},
		{"an entry that is null", `{"peerDependencies":{"lib":null}}`, "", "", "app@1.0.0", "its peerDependencies entry for lib is not a string"},
		// anUnparseableSpecOnAHostedPackageIsIncomplete
		{"a file spec on a stored package", `{"dependencies":{"lib":"file:../lib"}}`, "", "", "app@1.0.0",
			"its dependencies entry lib@file:../lib is not a range or dist-tag this rule can resolve"},
		{"an unknown tag", `{"optionalDependencies":{"lib":"next"}}`, "", "", "app@1.0.0",
			"its optionalDependencies entry lib@next is not a range or dist-tag this rule can resolve"},
		{"an alias with a spec that cannot be read", `{"dependencies":{"x":"npm:lib@workspace:*"}}`, "", "", "app@1.0.0",
			"its dependencies entry lib@workspace:* is not a range or dist-tag this rule can resolve"},
		{"a long spec is cut at 200 characters", `{"dependencies":{"lib":"git+` + strings.Repeat(big, 300) + `"}}`, "", "", "app@1.0.0",
			"its dependencies entry lib@git+" + strings.Repeat(big, 196) + "… is not a range or dist-tag this rule can resolve"},
		// anSbomThatDoesNotParseIsIncomplete
		{"an SBOM that is an array", `{}`, `[]`, "", "app@1.0.0",
			"its SBOM does not parse as CycloneDX JSON (java.lang.IllegalArgumentException: not a JSON object)"},
		{"an empty SBOM", `{}`, ` `, "", "app@1.0.0",
			"its SBOM does not parse as CycloneDX JSON (java.lang.IllegalArgumentException: not a JSON object)"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m := newMemory()
			m.host("app@1.0.0", "lib@1.0.0")
			if c.manifest != "" {
				m.manifests["app@1.0.0"] = c.manifest
			}
			if c.sbom != "" {
				m.sboms["app@1.0.0"] = c.sbom
			}
			if c.unreadable != "" {
				m.unreadable[c.unreadable] = true
			}
			m.manifest("lib@1.0.0")
			same(t, "gap", m.incomplete(t, "app@1.0.0"), Incomplete{c.coordinate, c.reason})
		})
	}

	// The text of a syntax error is the parser's own, so only its frame is
	// the same as in Java.
	t.Run("an SBOM that is not JSON", func(t *testing.T) {
		m := newMemory()
		m.host("app@1.0.0")
		m.manifest("app@1.0.0")
		m.sboms["app@1.0.0"] = "["
		gap := m.incomplete(t, "app@1.0.0")
		if gap.Coordinate != "app@1.0.0" || !strings.HasPrefix(gap.Reason, "its SBOM does not parse as CycloneDX JSON (") || !strings.HasSuffix(gap.Reason, ")") {
			t.Errorf("gap: %+v", gap)
		}
	})
	t.Run("an unreadable SBOM", func(t *testing.T) {
		m := &failingSBOM{newMemory()}
		m.host("app@1.0.0")
		m.manifest("app@1.0.0")
		result, gap := Closure([]string{"app@1.0.0"}, m.hosted, m)
		if gap != nil || len(result.Broken) != 1 || result.Broken[0] != (Incomplete{"app@1.0.0", "its SBOM could not be read (java.io.IOException: blob abc is larger than 33554432 bytes)"}) {
			t.Errorf("gap %+v, broken %+v", gap, result.Broken)
		}
	})
	t.Run("the walk goes on past a broken version and names every one", func(t *testing.T) {
		m := newMemory()
		m.host("app@1.0.0", "app@0.9.0", "lib@1.0.0", "lib@2.0.0", "ok@1.0.0", "dep@1.0.0", "late@1.0.0")
		m.manifest("app@0.9.0")
		m.manifest("lib@1.0.0")
		m.manifest("lib@2.0.0")
		m.manifests["app@1.0.0"] = `{"dependencies":{"lib":"file:../lib"}}`
		m.manifest("ok@1.0.0", "dependencies", "dep", "1.0.0")
		m.manifest("dep@1.0.0", "dependencies", "late", "1.0.0")
		result, gap := Closure([]string{"app@1.0.0", "ok@1.0.0"}, m.hosted, m)
		if gap != nil {
			t.Fatal(gap)
		}
		same(t, "reached", keysOf(result.Reached), []string{"dep@1.0.0", "late@1.0.0"})
		if len(result.Broken) != 2 || result.Broken[0].Coordinate != "app@1.0.0" || result.Broken[1].Coordinate != "late@1.0.0" {
			t.Errorf("broken %+v", result.Broken)
		}
	})
	t.Run("what follows the first JSON value is not read", func(t *testing.T) {
		m := newMemory()
		m.host("app@1.0.0", "lib@1.0.0")
		m.manifests["app@1.0.0"] = `{"dependencies":{"lib":"1.0.0"}} trailing`
		m.manifest("lib@1.0.0")
		same(t, "reached", keysOf(m.closed(t, "app@1.0.0")), []string{"lib@1.0.0"})
	})
	t.Run("the walk stops after 20000 versions", func(t *testing.T) {
		m := newMemory()
		for i := 0; i <= MaxCoordinatesRead; i++ {
			c := fmt.Sprintf("p%05d@1.0.0", i)
			m.host(c)
			m.manifests[c] = `{}`
		}
		same(t, "gap", m.incomplete(t, m.hosted...), Incomplete{fmt.Sprintf("p%05d@1.0.0", MaxCoordinatesRead), "the walk passed 20000 versions"})
		// Exactly the limit is still a whole walk.
		m.hosted = m.hosted[:MaxCoordinatesRead]
		same(t, "reached", m.closed(t, m.hosted...), map[string]string{})
	})
	if MaxDocumentBytes != 33554432 {
		t.Errorf("the document limit is %d", MaxDocumentBytes)
	}
}

type failingSBOM struct{ *memory }

func (f *failingSBOM) SBOM(string) ([]byte, error) { return nil, tooLarge("blob abc") }

func TestFromPurl(t *testing.T) {
	cases := []struct{ purl, want string }{
		{"pkg:npm/lodash@4.17.21", "lodash@4.17.21"},
		{"pkg:npm/%40qits/ui@1.0.0", "@qits/ui@1.0.0"},
		{"pkg:npm/@qits/ui@1.0.0", "@qits/ui@1.0.0"},
		{"pkg:npm/%40qits%2Fui@1.0.0", "@qits/ui@1.0.0"},
		{"pkg:npm/plain@2.0.0?vcs_url=x@y", "plain@2.0.0"},
		{"pkg:npm/plain@2.0.0#sub@path", "plain@2.0.0"},
		{"pkg:npm/plain@1.0.0%2Bbuild", "plain@1.0.0+build"},
		{"pkg:npm/a+b@1.0.0", "a+b@1.0.0"},   // a "+" stays a "+"
		{"pkg:npm/a%zz@1.0.0", "a%zz@1.0.0"}, // not hex: as written
		{"pkg:npm/a@1.0.0%4", "a@1.0.0%4"},   // too short: as written
		{"pkg:npm/a@1.0.%40", "a@1.0.@"},
		{"pkg:maven/eu.wohlben.qits/x@1.0.0", ""},
		{"pkg:NPM/a@1.0.0", ""},
		{"pkg:npm/a", ""},
		{"pkg:npm/@1.0.0", ""},
		{"pkg:npm/a@", ""},
		{"pkg:npm/a@%20", ""},
		{"pkg:npm/%20@1.0.0", ""},
		{"pkg:npm//a@1.0.0", ""},
		{"pkg:npm/a/@1.0.0", ""},
		{"", ""},
	}
	for _, c := range cases {
		if got := fromPurl(c.purl); got != c.want {
			t.Errorf("fromPurl(%q) = %q, want %q", c.purl, got, c.want)
		}
	}
}

// render writes a range as its comparator sets, so a test can state the
// desugaring.
func render(r Range) string {
	var sets []string
	for _, set := range r.sets {
		var parts []string
		for _, c := range set {
			text := c.version.major + "." + c.version.minor + "." + c.version.patch
			if c.version.isPrerelease() {
				text += "-" + strings.Join(c.version.prerelease, ".")
			}
			parts = append(parts, c.operator+text)
		}
		if len(parts) == 0 {
			parts = []string{"<any>"}
		}
		sets = append(sets, strings.Join(parts, " "))
	}
	return strings.Join(sets, " || ")
}

func TestRangeDesugaring(t *testing.T) {
	const bad = "<error>"
	cases := []struct{ spec, want string }{
		// The examples of java-surface.md, section 17.3.2.
		{"1.2.3", "=1.2.3"},
		{"1", ">=1.0.0 <2.0.0-0"},
		{"1.2", ">=1.2.0 <1.3.0-0"},
		{"*", "<any>"},
		{"x", "<any>"},
		{"X", "<any>"},
		{"", "<any>"},
		{"^1.2.3", ">=1.2.3 <2.0.0-0"},
		{"^0.2.3", ">=0.2.3 <0.3.0-0"},
		{"^0.0.3", ">=0.0.3 <0.0.4-0"},
		{"^0", ">=0.0.0 <1.0.0-0"},
		{"^0.0", ">=0.0.0 <0.1.0-0"},
		{"^0.0.x", ">=0.0.0 <0.1.0-0"},
		{"^1.x", ">=1.0.0 <2.0.0-0"},
		{"^*", "<any>"},
		{"~1.2.3", ">=1.2.3 <1.3.0-0"},
		{"~>1.2.3", ">=1.2.3 <1.3.0-0"},
		{"~1.2", ">=1.2.0 <1.3.0-0"},
		{"~1", ">=1.0.0 <2.0.0-0"},
		{"~x", "<any>"},
		{">1.2", ">=1.3.0"},
		{">1", ">=2.0.0"},
		{">1.2.3", ">1.2.3"},
		{"<1.2", "<1.2.0-0"},
		{"<1.2.3", "<1.2.3"},
		{"<=1.2", "<1.3.0-0"},
		{"<=1.2.3", "<=1.2.3"},
		{">=1.2", ">=1.2.0"},
		{"1.2 - 2", ">=1.2.0 <3.0.0-0"},
		{"1.2.3 - 2.3.4", ">=1.2.3 <=2.3.4"},
		{"1.2.3 - 2.3", ">=1.2.3 <2.4.0-0"},
		{"* - 2", "<3.0.0-0"},
		{"1 - *", ">=1.0.0"},
		// Operators, spaces, "v", build metadata, prereleases.
		{"=1.2.3", "=1.2.3"},
		{"=1.2", ">=1.2.0 <1.3.0-0"},
		{"v1.2.3", "=1.2.3"},
		{"^v1.2.3", ">=1.2.3 <2.0.0-0"},
		{"1.2.3+build.5", "=1.2.3"},
		{"1.2.3-rc.1+build", "=1.2.3-rc.1"},
		{"^1.2.0-rc.1", ">=1.2.0-rc.1 <2.0.0-0"},
		{">= 1.0.0 < 2", ">=1.0.0 <2.0.0-0"},
		{">=1.0.0\t<2", ">=1.0.0 <2.0.0-0"},
		{">=1.0.0\x0B<2", ">=1.0.0 <2.0.0-0"}, // Java's \s has the vertical tab
		{"~> 1.2", ">=1.2.0 <1.3.0-0"},
		{"> = 1.2.3", ">=1.2.3"},
		{"  ^1.0.0  ||  ^3.0.0  ", ">=1.0.0 <2.0.0-0 || >=3.0.0 <4.0.0-0"},
		{"1.0.0 ||", "=1.0.0 || <any>"},
		{"||", "<any> || <any>"},
		{">x", "<0.0.0-0"},
		{"<*", "<0.0.0-0"},
		{">=*", "<any>"},
		{"<=x", "<any>"},
		{"1.x.3", ">=1.0.0 <2.0.0-0"}, // what follows a wildcard is not read
		{"1.2.x", ">=1.2.0 <1.3.0-0"},
		// Numbers are raised as big integers: a calver major, and one that
		// fits no machine number.
		{"^2026.801.63140", ">=2026.801.63140 <2027.0.0-0"},
		{"~2026.801", ">=2026.801.0 <2026.802.0-0"},
		{"^99999999999999999999.1.0", ">=99999999999999999999.1.0 <100000000000000000000.0.0-0"},
		{"<=18446744073709551615", "<18446744073709551616.0.0-0"},
		// A leading zero is no version. Java raises the number first where
		// only the raised number is used, and so reads these three; the port
		// agrees with it.
		{"01.2.3", bad},
		{"01", bad},
		{"^01", bad},
		{"<01", bad},
		{"1.02.3", bad},
		{"<=01", "<2.0.0-0"},
		{">01", ">=2.0.0"},
		{"<=1.02", "<1.3.0-0"},
		{"<=01.02", bad},
		// Not a range.
		{"latest", bad},
		{"file:x", bad},
		{"file:../ui", bad},
		{"workspace:*", bad},
		{"git+https://example.test/a.git", bad},
		{"github:owner/repo", bad},
		{"https://example.test/a.tgz", bad},
		{"1.2.3.4", bad},
		{"1.2-rc", bad}, // a prerelease on a partial version
		{"1.x-rc", bad},
		{"1.2.3-", bad},
		{"1.2.3-01", bad}, // a prerelease number with a leading zero
		{"1.2.3-a..b", bad},
		{"^^1", bad},
		{"<>1", bad},
		{">=1 - 2", bad}, // an operator in a hyphen range
		{"1 - 2 - 3", bad},
		{"1 -2", bad},
		{"1.0.0 | 2.0.0", bad},
		{"１.2.3", bad}, // a digit that is not ASCII
	}
	for _, c := range cases {
		got := bad
		if r, err := ParseRange(c.spec); err == nil {
			got = render(r)
		}
		if got != c.want {
			t.Errorf("ParseRange(%q) = %s, want %s", c.spec, got, c.want)
		}
	}
}

// TestRangeMatches holds every case of
// NpmKeepClosureTest.rangesDesugarTheWayNodeSemverDoes, and more.
func TestRangeMatches(t *testing.T) {
	cases := []struct {
		spec, version string
		want          bool
	}{
		{"^1.2.3", "1.9.9", true},
		{"^1.2.3", "2.0.0", false},
		{"^1.2.3", "1.2.2", false},
		{"^0.2.3", "0.2.9", true},
		{"^0.2.3", "0.3.0", false},
		{"^0.0.3", "0.0.4", false},
		{"~1.2", "1.2.7", true},
		{"~1.2", "1.3.0", false},
		{"~1", "1.9.0", true},
		{"1.x", "1.4.0", true},
		{"1.x", "2.0.0", false},
		{"*", "2026.1003.1", true},
		{"", "0.0.1", true},
		{">= 1.0.0 < 2", "1.5.0", true},
		{">=1.0.0 <2", "2.0.0", false},
		{"<=1.2", "1.2.9", true},
		{">1.2", "1.2.9", false},
		{">1.2", "1.3.0", true},
		{"1.2.3 - 2.3", "2.3.9", true},
		{"1.2.3 - 2.3.4", "2.3.5", false},
		{"^1.0.0 || ^3.0.0", "3.1.0", true},
		{"^1.0.0 || ^3.0.0", "2.1.0", false},
		{"^1.0.0", "1.2.0-rc.1", false},              // a prerelease the range does not name
		{"^1.2.0-rc.1", "1.2.0-rc.2", true},          // one of the same core version it does
		{"^2026.801.63140", "2026.904.202810", true}, // calver majors
		// More of the prerelease rule.
		{"^1.2.0-rc.1", "1.3.0-rc.1", false}, // another core version
		{"^1.2.0-rc.1", "1.2.0-rc.0", false}, // below the bound
		{"^1.2.0-rc.1", "1.3.0", true},
		{"*", "1.0.0-rc.1", false},
		{"", "1.0.0-rc.1", false},
		{">=1.0.0-0", "1.0.0-main.gabc1234", true},
		{">=1.0.0-0", "1.0.1-main.gabc1234", false},
		{"1.0.0-rc.1", "1.0.0-rc.1", true},
		{"<2", "1.9.9", true},
		{"<2", "2.0.0-rc.1", false}, // the -0 bound keeps the prereleases of 2.0.0 out
		{"^1.0.0 || >=3.0.0-0", "3.0.0-rc.1", true},
		{">x", "9.9.9", false},
		{"1.0.0", "1.0.0+build", true},
		{"^2026.801.63140", "2027.101.1", false},
		{"^2026.801.63140", "2026.905.1-main.gabc1234", false},
		// A version that is not semver satisfies nothing.
		{"*", "nightly", false},
		{"*", "1.0", false},
	}
	for _, c := range cases {
		r, err := ParseRange(c.spec)
		if err != nil {
			t.Errorf("ParseRange(%q): %v", c.spec, err)
			continue
		}
		if got := r.Matches(c.version); got != c.want {
			t.Errorf("%q matches %q = %v, want %v (%s)", c.spec, c.version, got, c.want, render(r))
		}
	}
}

// TestSemverAgreesWithTheFamily holds this package's copy of the semver
// rule to the npm family's (npm.ParseSemver, npm.CompareVersions).
func TestSemverAgreesWithTheFamily(t *testing.T) {
	versions := []string{
		"0.0.1", "0.0.4", "1.0.0", "1.0.0-rc.1", "1.0.0-rc.2", "1.0.0-rc.10", "1.0.0-2", "1.0.0-alpha", "1.0.0-alpha.1",
		"1.0.0-alpha.beta", "1.0.0+build", "2026.801.63140", "2026.801.85149", "2026.801.85149-main.g21655ba",
		"2026.801.85149-main.g0fe7780", "2026.801.85149-main.gd43d710", "10.0.0", "9.0.0", "99999999999999999999.0.0",
		"1.0.0-01", "01.0.0", "1.0", "v1.0.0", "nightly", "rolling", "", "1.0.0-", "1.0.0-a..b", "1.0.0\n",
	}
	sign := func(n int) int {
		switch {
		case n < 0:
			return -1
		case n > 0:
			return 1
		}
		return 0
	}
	for _, a := range versions {
		mine, ok := parseVersion(a)
		theirs, okTheirs := npm.ParseSemver(a)
		if ok != okTheirs || (ok && mine.isPrerelease() != theirs.IsPrerelease()) {
			t.Errorf("parse %q: here %v, the family %v", a, ok, okTheirs)
		}
		for _, b := range versions {
			if got, want := sign(byPrecedence(a, b)), sign(npm.CompareVersions(a, b)); got != want {
				t.Errorf("order of %q and %q: here %d, the family %d", a, b, got, want)
			}
		}
	}
	// The three rules the Java class names.
	for _, pair := range [][2]string{
		{"1.0.0-rc.1", "1.0.0"}, {"1.0.0-2", "1.0.0-alpha"}, {"1.0.0-rc.2", "1.0.0-rc.10"},
		{"2026.801.63140", "2026.801.85149"}, {"nightly", "0.0.1"}, {"nightly", "rolling"},
		{"2026.801.85149-main.g0fe7780", "2026.801.85149-main.g21655ba"},
	} {
		if byPrecedence(pair[0], pair[1]) >= 0 || byPrecedence(pair[1], pair[0]) <= 0 {
			t.Errorf("%q must be below %q", pair[0], pair[1])
		}
	}
	if byPrecedence("1.0.0+a", "1.0.0+b") != 0 {
		t.Error("build metadata must not count")
	}
	// Java compares two texts by UTF-16 unit: a character outside the basic
	// plane is below U+FFFF there, and above it in byte order.
	if javaCompare("\U0001F600", "\uFFFF") >= 0 || javaCompare("a", "b") >= 0 || javaCompare("b", "a") <= 0 || javaCompare("a", "a") != 0 {
		t.Error("javaCompare")
	}
}

func TestProbe(t *testing.T) {
	m := newMemory()
	m.host("a@1.0.0", "b@1.0.0", "lib@1.0.0")
	// A spec that cannot be resolved is no finding on a version nothing keeps.
	m.manifests["a@1.0.0"] = `{"dependencies":{"lib":"file:../lib"}}`
	m.manifests["b@1.0.0"] = `not json`
	same(t, "a", Probe(m, "a@1.0.0"), "")
	same(t, "b", Probe(m, "b@1.0.0"), "its manifest does not parse as a JSON object")
	same(t, "sbom", Probe(&failingSBOM{m}, "a@1.0.0"), "its SBOM could not be read (java.io.IOException: blob abc is larger than 33554432 bytes)")
}
