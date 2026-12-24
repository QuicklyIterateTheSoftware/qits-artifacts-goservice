package purge

import (
	"strings"
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/config"
)

// The naming rules of step 1, with the look-alikes that must not match.
func TestTheNamingRules(t *testing.T) {
	x := newTargets("x", "qits", map[string]bool{"x-service": true, "x-frontend": true})
	qits := newTargets("qits-system", "qits", map[string]bool{"qits-system-service": true})

	for _, c := range []struct {
		t    targets
		site string
		want bool
	}{
		{x, "@contracts/x", true}, {x, "@changelog/x-service", true}, {x, "@userflows/x-frontend", true}, {x, "@a/x", true},
		{x, "@contracts/xy", false}, {x, "@contracts/x-other", false}, {x, "@contracts/x-service-2", false},
		{x, "x", false}, {x, "contracts/x", false}, {x, "@/x", false}, {x, "@x", false}, {x, "@contracts/a/x", false},
		{x, "@contracts/X", false}, {x, "@contracts/", false},
		// The part after the FIRST slash, whole.
		{x, "@contracts/x/extra", false},
		{qits, "@contracts/qits-system", true}, {qits, "@contracts/qits-system-runner", false}, {qits, "@contracts/system", false},
	} {
		if got := c.t.namesSite(c.site); got != c.want {
			t.Errorf("namesSite(%s, %q) = %v", c.t.application, c.site, got)
		}
	}

	for _, c := range []struct {
		t        targets
		artifact string
		want     bool
	}{
		{x, "x", true}, {x, "x-golden-masters", true}, {x, "x-service", true}, {x, "x-frontend", true},
		{x, "x-service-pacts-y-service", true}, {x, "y-service-pacts-x-service", true},
		{x, "xy-golden-masters", false}, {x, "x-other-service-pacts-y", false}, {x, "y-pacts-x-other-service", false},
		// A provider or a consumer is needed.
		{x, "x-service-pacts-", false}, {x, "-pacts-x-service", false},
		// Only the application has golden masters by its own name.
		{x, "x-service-golden-masters", false}, {x, "x-pacts-y", false}, {x, "y-pacts-x", false},
		{x, "xx", false}, {x, "", false}, {x, "a-x-service-pacts-y", false}, {x, "y-pacts-x-service-b", false},
		{qits, "qits-system", true}, {qits, "qits-system-golden-masters", true}, {qits, "system-golden-masters", false},
		{qits, "qits-system-runner-daemon", false}, {qits, "qits-system-service-pacts-qits-ci-service", true},
	} {
		if got := c.t.namesMavenArtifact(c.artifact); got != c.want {
			t.Errorf("namesMavenArtifact(%s, %q) = %v", c.t.application, c.artifact, got)
		}
	}

	// A' is A without ONE leading qits-; each name once, in Java's order.
	for _, c := range []struct {
		t    targets
		want string
	}{
		{x, "@qits/x-golden-masters @qits/x @qits/x-frontend @qits/x-service"},
		{qits, "@qits/system-golden-masters @qits/qits-system @qits/system @qits/qits-system-service"},
		{newTargets("qits-qits-a", "qits", map[string]bool{"qits-a": true}), "@qits/qits-a-golden-masters @qits/qits-qits-a @qits/qits-a"},
	} {
		if got := strings.Join(c.t.npmPackages(), " "); got != c.want {
			t.Errorf("npmPackages(%s) = %s", c.t.application, got)
		}
	}

	images := []string{"qits", "other-images"}
	for _, c := range []struct {
		packageType, name string
		want              bool
	}{
		{"maven", "eu.wohlben.qits:x-golden-masters", true}, {"maven", "eu.wohlben.qits:xy-golden-masters", false},
		{"maven", "eu.wohlben.qits.x:x", false}, {"maven", "x-golden-masters", false}, {"maven", "com.example:x", false},
		{"npm", "@qits/x", true}, {"npm", "@qits/x-golden-masters", true}, {"npm", "@qits/x-service", true},
		{"npm", "@qits/xy", false}, {"npm", "x", false}, {"npm", "@other/x", false},
		{"docker", "qits/x", true}, {"docker", "other-images/x", true}, {"docker", "qits/xy", false}, {"docker", "x", false},
		{"docker", "qits/x-service", false}, {"docker", "elsewhere/x", false},
		{"daemon", "x", true}, {"daemon", "x-service", true}, {"daemon", "xy", false}, {"daemon", "x-golden-masters", false},
		{"go", "x", false}, {"go", "x-service", false}, {"docs", "@contracts/x", false}, {"Maven", "eu.wohlben.qits:x", false},
	} {
		if got := x.namesSbom(c.packageType, c.name, images); got != c.want {
			t.Errorf("namesSbom(%q, %q) = %v", c.packageType, c.name, got)
		}
	}
}

// Java: ApplicationPurge.platformArtifactIdOf.
func TestThePlatformArtifactOfAPath(t *testing.T) {
	for _, c := range []struct {
		parsed                   bool
		groupID, artifactID, rel string
		want                     string
		ours                     bool
	}{
		{true, "eu.wohlben.qits", "x", "eu/wohlben/qits/x/1/x-1.pom", "x", true},
		// The parsed group decides: this is eu.wohlben.qits.x:foo, never the artifact x.
		{true, "eu.wohlben.qits.x", "foo", "eu/wohlben/qits/x/foo/1/foo-1.pom", "foo", false},
		{true, "com.example", "x", "com/example/x/1/x-1.pom", "x", false},
		// Not parsed: the segment after the group, with at least five segments.
		{false, "", "", "eu/wohlben/qits/x/maven-metadata.xml", "x", true},
		{false, "", "", "eu/wohlben/qits/x/1/other.txt", "x", true},
		{false, "", "", "eu/wohlben/qits/maven-metadata.xml", "", false},
		{false, "", "", "eu/wohlben/qitsx/x/maven-metadata.xml", "", false},
		{false, "", "", "com/example/a/x/maven-metadata.xml", "", false},
	} {
		got, ours := platformArtifactOfPath(c.parsed, c.groupID, c.artifactID, c.rel)
		if ours != c.ours || (ours && got != c.want) {
			t.Errorf("platformArtifactOfPath(%v, %q) = %q %v", c.parsed, c.rel, got, ours)
		}
	}
}

// The purge deletes SBOMs of modules that are gone, so it must look under the
// store's module prefix (qits-4823).
func TestTheSettingsTakeTheModulePrefix(t *testing.T) {
	for prefix, want := range map[string]string{"": "qits.example.test", "qits.example.org": "qits.example.org"} {
		s, err := new(service).load(&app.Deps{Config: config.Config{Domain: "example.test", GoPrefix: prefix}})
		if err != nil || s.GoModulePrefix != want {
			t.Errorf("prefix %q: %q %v, want %q", prefix, s.GoModulePrefix, err, want)
		}
	}
}
