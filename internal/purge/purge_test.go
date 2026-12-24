package purge

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/contenthash"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/settings"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

// The cases are the Java service's ApplicationPurgeTest. The Java suite
// writes its rows straight into the tables; here everything is published
// through the real routes with a CI-run token (the artifact-level Maven
// file, the hash of a version without files and the release origins are
// the exceptions: no route writes them).
//
// Two kinds of artifact are the point of the seed. The look-alikes: each is
// one a prefix or substring match would take (@contracts/xy and
// @contracts/x-other beside @contracts/x, xy-golden-masters beside
// x-golden-masters, x-other-service-pacts-y beside the application's own
// pacts, the GROUP eu.wohlben.qits.x beside the artifact x, the image xy
// beside x). And the publishers: every version the purge is meant to take
// has a release origin (or, for docs, git.repository.name) naming x-service
// or x-frontend, while y-service-pacts-x-service is y-service's: the
// consumer publishes it, so naming x-service leaves it.

const (
	both         = `{"project":"qits","repositories":["x-service","x-frontend"]}`
	onlyXService = `{"project":"qits","repositories":["x-service"]}`
	v1, v2, v3   = "2100.1.0", "2100.2.0", "2100.3.0"
	xgm          = "x-golden-masters"
	npmXgm       = "@qits/x-golden-masters"
)

var artifacts = []string{xgm, "x-service-pacts-y-service", "y-service-pacts-x-service", "xy-golden-masters", "x-other-service-pacts-y"}

// seedOptions change the release origins of the seed.
type seedOptions struct {
	// noOrigin: "<type> <name>" of packages that get no release origin.
	noOrigin map[string]bool
	// noRepository: packages whose origin names a release request and no
	// repository.
	noRepository map[string]bool
}

// seed is the @BeforeEach of the Java suite.
func seed(w *world, o seedOptions) {
	w.t.Helper()
	w.site("@contracts/x", v1, "")
	w.site("@changelog/x-service", v1, "")
	w.site("@changelog/x-service", v2, "")
	// Named for nothing here, but published FROM a named repository.
	w.site("@changelog/z-thing", v1, "x-frontend")
	w.site("@contracts/xy", v1, "")
	w.site("@contracts/x-other", v1, "x-other")

	// One release pom per artifact with a content hash, a second version
	// and a jar of the application's golden masters, an artifact-level file
	// (it goes with the artifact), and the GROUP eu.wohlben.qits.x, which
	// is not the artifact x.
	for _, artifactID := range artifacts {
		w.mavenFile(group, artifactID, v1, ".pom", true)
	}
	w.mavenFile(group, xgm, v1, ".jar", false)
	w.mavenFile(group, xgm, v2, ".pom", false)
	w.mavenArtifactLevelFile("eu/wohlben/qits/x-golden-masters/maven-metadata.xml.sha1")
	w.mavenFile(group+".x", "foo", v1, ".pom", false)

	for _, name := range []string{npmXgm, "@qits/xy-golden-masters"} {
		w.npmVersion(name, v1, "latest")
	}

	w.image("x", v1, "x")
	w.image("xy", v1, "xy")

	w.sbom("docker", "qits/x", v1)
	w.sbom("maven", group+":"+xgm, v1)
	w.sbom("docker", "qits/xy", v1)

	// Who published what. @changelog/z-thing is attributed by its docs
	// metadata alone.
	for _, origin := range [][4]string{
		{"docs", "@contracts/x", v1, "x-service"},
		{"docs", "@changelog/x-service", v1, "x-service"},
		{"docs", "@changelog/x-service", v2, "x-service"},
		{"maven", group + ":" + xgm, v1, "x-service"},
		{"maven", group + ":" + xgm, v2, "x-service"},
		{"maven", group + ":x-service-pacts-y-service", v1, "x-service"},
		// The consumer's pacts against x-service are the consumer's release.
		{"maven", group + ":y-service-pacts-x-service", v1, "y-service"},
		{"npm", npmXgm, v1, "x-service"},
		{"docker", "qits/x", v1, "x-service"},
	} {
		key := origin[0] + " " + origin[1]
		switch {
		case o.noOrigin[key]:
		case o.noRepository[key]:
			w.origin(origin[0], origin[1], origin[2], "")
		default:
			w.origin(origin[0], origin[1], origin[2], origin[3])
		}
	}
}

// Java: thePurgeTakesExactlyTheApplicationsPackagesAndSaysSo,
// aSecondPurgeFindsNothingAndSaysSo.
func TestThePurgeTakesExactlyTheApplicationsPackagesAndSaysSo(t *testing.T) {
	w := start(t, FamilyWith(noGrace()))
	seed(w, seedOptions{})
	before := w.state()
	want := lines(
		docsLines(t, "@changelog/x-service", v1), docsLines(t, "@changelog/x-service", v2),
		docsLines(t, "@changelog/z-thing", v1), docsLines(t, "@contracts/x", v1),
		mavenLines(t, mavenPath(group, xgm, v1, ".pom")), mavenLines(t, mavenPath(group, xgm, v1, ".jar")),
		mavenLines(t, mavenPath(group, xgm, v2, ".pom")), mavenLines(t, "eu/wohlben/qits/x-golden-masters/maven-metadata.xml.sha1"),
		mavenLines(t, mavenPath(group, "x-service-pacts-y-service", v1, ".pom")),
		[]string{"row maven-hash " + group + ":" + xgm + "@" + v1, "row maven-hash " + group + ":x-service-pacts-y-service@" + v1},
		w.npmLines(npmXgm, v1), []string{"row npm-tag " + npmXgm + " latest=" + v1, "row npm-hash " + npmXgm + "@" + v1},
		ociTag("x", v1, "x"), ociBuild("x", "x"),
		sbomLines(t, "docker", "qits/x", v1), sbomLines(t, "maven", group+":"+xgm, v1),
	)

	equal(t, "the report", w.removed("x", both), []string{
		"docs docs @changelog/x-service [2100.1.0, 2100.2.0]",
		"docs docs @changelog/z-thing [2100.1.0]",
		"docs docs @contracts/x [2100.1.0]",
		"maven maven eu.wohlben.qits:x-golden-masters [2100.1.0, 2100.2.0]",
		"maven maven eu.wohlben.qits:x-service-pacts-y-service [2100.1.0]",
		"npm npm @qits/x-golden-masters [2100.1.0]",
		"oci qits x [2100.1.0, manifest x]",
		"sbom sboms docker/qits/x [2100.1.0]",
		"sbom sboms maven/eu.wohlben.qits:x-golden-masters [2100.1.0]",
	})

	// What went is gone from the rows and from the volume. Every
	// look-alike, the consumer's pacts against x-service and every release
	// origin are not in the list, so they stand.
	after := w.state()
	equal(t, "what went", minus(before, after), want)
	// The tombstone: a decommissioned coordinate never comes to mean other bytes.
	equal(t, "what came", minus(after, before), []string{"row npm-tombstone " + npmXgm + "@" + v1})
	for _, stays := range lines(
		docsLines(t, "@contracts/xy", v1), docsLines(t, "@contracts/x-other", v1),
		mavenLines(t, mavenPath(group, "xy-golden-masters", v1, ".pom")), mavenLines(t, mavenPath(group, "x-other-service-pacts-y", v1, ".pom")),
		mavenLines(t, mavenPath(group, "y-service-pacts-x-service", v1, ".pom")), mavenLines(t, mavenPath(group+".x", "foo", v1, ".pom")),
		[]string{"row maven-hash " + group + ":xy-golden-masters@" + v1, "row npm-hash @qits/xy-golden-masters@" + v1,
			"row npm @qits/xy-golden-masters@" + v1, "row npm-tag @qits/xy-golden-masters latest=" + v1,
			"row origin docs @contracts/x " + v1, "row origin docker qits/x " + v1},
		ociTag("xy", v1, "xy"), ociBuild("xy", "xy"), sbomLines(t, "docker", "qits/xy", v1),
	) {
		if !after[stays] {
			t.Errorf("must stand: %s", stays)
		}
	}

	// Idempotent: a second identical call finds nothing and says so.
	res, body := w.purge("x", both)
	if res.StatusCode != 200 || body != `{"application":"x","removed":[]}` {
		t.Errorf("the second purge: %d %s", res.StatusCode, body)
	}
	equal(t, "the second purge removes nothing", minus(after, w.state()), []string{})
}

// Java: onlyThePlatformMayPurgeAndARefusalRemovesNothing.
func TestOnlyThePlatformMayPurgeAndARefusalRemovesNothing(t *testing.T) {
	w := start(t, FamilyWith(noGrace()))
	seed(w, seedOptions{})
	before := w.state()
	path := "/artifacts/api/applications/x/purge"
	json := map[string]string{"Content-Type": "application/json"}
	for _, c := range []struct {
		name, bearer string
		want         int
	}{
		{"an admin", w.env.Idp.Admin(t), 403},
		{"an agent", w.env.Idp.Agent(t), 403},
		{"a CI run", w.env.Idp.CIRun(t), 403},
		{"no credential", "", 401},
	} {
		if res, body := w.send("POST", path, c.bearer, []byte(both), json); res.StatusCode != c.want {
			t.Errorf("%s: %d %s, want %d", c.name, res.StatusCode, body, c.want)
		}
	}
	after := w.state()
	equal(t, "a refusal removes nothing", minus(before, after), []string{})
	equal(t, "a refusal adds nothing", minus(after, before), []string{})
}

// Java: aPurgeNamingNoRepositoryRemovesNothing. The application's name
// makes candidates; only a named repository's records attribute a version.
func TestAPurgeNamingNoRepositoryRemovesNothing(t *testing.T) {
	w := start(t, FamilyWith(noGrace()))
	seed(w, seedOptions{})
	before := w.state()
	// No Content-Type is needed: the body is read as raw text.
	for _, body := range []string{`{"project":"qits"}`, `{"project":"qits","repositories":[]}`, `{"project":"qits","repositories":null}`, `{"project":"qits","other":1}`} {
		res, out := w.send("POST", "/artifacts/api/applications/x/purge", w.env.Idp.System(t), []byte(body), nil)
		if res.StatusCode != 200 || out != `{"application":"x","removed":[]}` {
			t.Errorf("body %q: %d %s", body, res.StatusCode, out)
		}
	}
	equal(t, "nothing went", minus(before, w.state()), []string{})
}

// Java: aVersionWithNoRecordedPublisherStays. No row at all for the
// contract site; a row naming no repository for the npm package.
func TestAVersionWithNoRecordedPublisherStays(t *testing.T) {
	w := start(t, FamilyWith(noGrace()))
	seed(w, seedOptions{noOrigin: map[string]bool{"docs @contracts/x": true}, noRepository: map[string]bool{"npm " + npmXgm: true}})
	var log bytes.Buffer
	w.env.Deps.Log = slog.New(slog.NewTextHandler(&log, nil))
	before := w.state()

	equal(t, "the report", w.removed("x", both), []string{
		"docs docs @changelog/x-service [2100.1.0, 2100.2.0]",
		"docs docs @changelog/z-thing [2100.1.0]",
		"maven maven eu.wohlben.qits:x-golden-masters [2100.1.0, 2100.2.0]",
		"maven maven eu.wohlben.qits:x-service-pacts-y-service [2100.1.0]",
		"oci qits x [2100.1.0, manifest x]",
		"sbom sboms docker/qits/x [2100.1.0]",
		"sbom sboms maven/eu.wohlben.qits:x-golden-masters [2100.1.0]",
	})
	after := w.state()
	for _, stays := range lines(docsLines(t, "@contracts/x", v1), w.npmLines(npmXgm, v1),
		[]string{"row npm-tag " + npmXgm + " latest=" + v1, "row npm-hash " + npmXgm + "@" + v1}) {
		if !before[stays] || !after[stays] {
			t.Errorf("must stand: %s", stays)
		}
	}
	// The Java service's sentence, at WARN.
	for _, sentence := range []string{
		"application purge of x keeps docs @contracts/x 2100.1.0: no publisher is recorded for it",
		"application purge of x keeps npm @qits/x-golden-masters 2100.1.0: no publisher is recorded for it",
	} {
		if !strings.Contains(log.String(), `level=WARN msg="`+sentence+`"`) {
			t.Errorf("no WARN line %q in:\n%s", sentence, log.String())
		}
	}
}

// Java: aNameTwoRepositoriesPublishLosesOnlyTheNamedRepositorysVersions.
// One name, two publishers, in every type: x-service retired and
// x-goservice still publishes under the same names. Only x-service's
// versions go, the report lists exactly those, and each package stays
// whole for x-goservice: its dist-tag, its manifests, its artifact-level file.
func TestANameTwoRepositoriesPublishLosesOnlyTheNamedRepositorysVersions(t *testing.T) {
	w := start(t, FamilyWith(noGrace()))
	seed(w, seedOptions{})
	// docs: one later version attributed by its metadata, one by its
	// release origin only.
	w.site("@contracts/x", v3, "x-goservice")
	w.site("@contracts/x", "2100.4.0", "")
	w.origin("docs", "@contracts/x", "2100.4.0", "x-goservice")
	// maven: x-goservice's version keeps the artifact-level file; a content
	// hash whose files are gone is judged by its own version's publisher.
	w.mavenFile(group, xgm, v3, ".pom", true)
	w.origin("maven", group+":"+xgm, v3, "x-goservice")
	w.hashOnly(contenthash.Maven, group+":"+xgm, "2100.0.9")
	w.origin("maven", group+":"+xgm, "2100.0.9", "x-service")
	// npm: x-goservice's version keeps its own dist-tag; latest names x-service's.
	w.npmVersion(npmXgm, v3, "next")
	w.origin("npm", npmXgm, v3, "x-goservice")
	// oci: x-service's 2100.2.0 alone names the build x2; x-goservice's
	// 2100.1.1 also names the build x, so that manifest survives its
	// removed tag; one untagged manifest stays.
	w.image("x", v2, "x2")
	w.origin("docker", "qits/x", v2, "x-service")
	w.image("x", "2100.1.1", "x")
	w.origin("docker", "qits/x", "2100.1.1", "x-goservice")
	w.image("x", v3, "x3")
	w.origin("docker", "qits/x", v3, "x-goservice")
	w.image("x", "", "untagged")
	// sbom: judged by the publisher of the image tag it describes; 2100.5.0 has none.
	w.sbom("docker", "qits/x", v3)
	w.sbom("docker", "qits/x", "2100.5.0")

	before := w.state()
	want := lines(
		docsLines(t, "@changelog/x-service", v1), docsLines(t, "@changelog/x-service", v2), docsLines(t, "@contracts/x", v1),
		mavenLines(t, mavenPath(group, xgm, v1, ".pom")), mavenLines(t, mavenPath(group, xgm, v1, ".jar")),
		mavenLines(t, mavenPath(group, xgm, v2, ".pom")), mavenLines(t, mavenPath(group, "x-service-pacts-y-service", v1, ".pom")),
		[]string{"row maven-hash " + group + ":" + xgm + "@2100.0.9", "row maven-hash " + group + ":" + xgm + "@" + v1,
			"row maven-hash " + group + ":x-service-pacts-y-service@" + v1},
		w.npmLines(npmXgm, v1), []string{"row npm-tag " + npmXgm + " latest=" + v1, "row npm-hash " + npmXgm + "@" + v1},
		ociTag("x", v1, "x"), ociTag("x", v2, "x2"), ociBuild("x", "x2"),
		sbomLines(t, "docker", "qits/x", v1), sbomLines(t, "maven", group+":"+xgm, v1),
	)

	equal(t, "the report", w.removed("x", onlyXService), []string{
		"docs docs @changelog/x-service [2100.1.0, 2100.2.0]",
		"docs docs @contracts/x [2100.1.0]",
		"maven maven eu.wohlben.qits:x-golden-masters [2100.0.9, 2100.1.0, 2100.2.0]",
		"maven maven eu.wohlben.qits:x-service-pacts-y-service [2100.1.0]",
		"npm npm @qits/x-golden-masters [2100.1.0]",
		"oci qits x [2100.1.0, 2100.2.0, manifest x2]",
		"sbom sboms docker/qits/x [2100.1.0]",
		"sbom sboms maven/eu.wohlben.qits:x-golden-masters [2100.1.0]",
	})
	after := w.state()
	equal(t, "what went", minus(before, after), want)
	equal(t, "what came", minus(after, before), []string{"row npm-tombstone " + npmXgm + "@" + v1})
	for _, stays := range lines(
		// docs: x-goservice's two versions; x-frontend was not named this time.
		docsLines(t, "@contracts/x", v3), docsLines(t, "@contracts/x", "2100.4.0"), docsLines(t, "@changelog/z-thing", v1),
		// maven: x-goservice's version and the artifact-level file; hashes follow versions.
		mavenLines(t, mavenPath(group, xgm, v3, ".pom")), mavenLines(t, "eu/wohlben/qits/x-golden-masters/maven-metadata.xml.sha1"),
		[]string{"row maven-hash " + group + ":" + xgm + "@" + v3},
		// npm: x-goservice's tag and version.
		w.npmLines(npmXgm, v3), []string{"row npm-tag " + npmXgm + " next=" + v3},
		// oci: the surviving tags, the manifest a surviving tag shares, the untagged one.
		ociTag("x", "2100.1.1", "x"), ociTag("x", v3, "x3"), ociBuild("x", "x"), ociBuild("x", "x3"), ociBuild("x", "untagged"),
		// sbom: x-goservice's document and the unattributed one.
		sbomLines(t, "docker", "qits/x", v3), sbomLines(t, "docker", "qits/x", "2100.5.0"),
	) {
		if !after[stays] {
			t.Errorf("must stand: %s", stays)
		}
	}
	// Idempotent: what is left is x-goservice's or nobody's.
	equal(t, "the second purge", w.removed("x", onlyXService), []string{})
	equal(t, "the second purge removes nothing", minus(after, w.state()), []string{})
}

// The seed of the two tests below: the same names published by x-service of
// the project alpha, by x-service of beta, and by an x-service whose project
// is not recorded, in all five families.
const (
	alphas, betas, unknowns = "2100.1.0", "2100.2.0", "2100.3.0"
	purgeAlpha              = `{"project":"alpha","repositories":["x-service"]}`
)

func seedThreePublishers(w *world) {
	w.t.Helper()
	for version, project := range map[string]string{alphas: "alpha", betas: "beta", unknowns: ""} {
		// docs: a site attributed by its metadata, one by its release origin.
		w.siteOf("@changelog/x-service", version, "x-service", project)
		w.siteOf("@contracts/x", version, "", "")
		w.originOf("docs", "@contracts/x", version, "x-service", project)
		w.mavenFile(group, xgm, version, ".pom", true)
		w.originOf("maven", group+":"+xgm, version, "x-service", project)
		w.npmVersion(npmXgm, version, "of-"+version)
		w.originOf("npm", npmXgm, version, "x-service", project)
		w.image("x", version, version)
		w.originOf("docker", "qits/x", version, "x-service", project)
		w.sbom("docker", "qits/x", version)
	}
}

// qits-5116: a repository name is unique within its project only. The purge
// of alpha's x takes alpha's versions; beta's repository of the same name
// keeps its own, without a word.
func TestTwoProjectsWithARepositoryOfOneNameLoseOnlyTheNamedProjectsVersions(t *testing.T) {
	w := start(t, FamilyWith(noGrace()))
	seedThreePublishers(w)
	var log bytes.Buffer
	w.env.Deps.Log = slog.New(slog.NewTextHandler(&log, nil))
	before := w.state()
	want := lines(
		docsLines(t, "@changelog/x-service", alphas), docsLines(t, "@contracts/x", alphas),
		mavenLines(t, mavenPath(group, xgm, alphas, ".pom")), []string{"row maven-hash " + group + ":" + xgm + "@" + alphas},
		w.npmLines(npmXgm, alphas), []string{"row npm-tag " + npmXgm + " of-" + alphas + "=" + alphas, "row npm-hash " + npmXgm + "@" + alphas},
		ociTag("x", alphas, alphas), ociBuild("x", alphas),
		sbomLines(t, "docker", "qits/x", alphas),
	)
	equal(t, "the report", w.removed("x", purgeAlpha), []string{
		"docs docs @changelog/x-service [2100.1.0]",
		"docs docs @contracts/x [2100.1.0]",
		"maven maven eu.wohlben.qits:x-golden-masters [2100.1.0]",
		"npm npm @qits/x-golden-masters [2100.1.0]",
		"oci qits x [2100.1.0, manifest 2100.1.0]",
		"sbom sboms docker/qits/x [2100.1.0]",
	})
	after := w.state()
	equal(t, "what went", minus(before, after), want)
	if strings.Contains(log.String(), betas) {
		t.Errorf("the log speaks of another project's version:\n%s", log.String())
	}
	// A project with no such repository loses nothing and takes nothing.
	equal(t, "the purge of gamma", w.removed("x", `{"project":"gamma","repositories":["x-service"]}`), []string{})
	equal(t, "gamma's purge removes nothing", minus(after, w.state()), []string{})
}

// A named repository whose project is not recorded: the version stays, in
// every family, and the log says so.
func TestAVersionWhosePublisherHasNoProjectStays(t *testing.T) {
	w := start(t, FamilyWith(noGrace()))
	seedThreePublishers(w)
	var log bytes.Buffer
	w.env.Deps.Log = slog.New(slog.NewTextHandler(&log, nil))
	w.removed("x", purgeAlpha)
	after := w.state()
	for _, stays := range lines(
		docsLines(t, "@changelog/x-service", unknowns), docsLines(t, "@contracts/x", unknowns),
		mavenLines(t, mavenPath(group, xgm, unknowns, ".pom")), w.npmLines(npmXgm, unknowns),
		ociTag("x", unknowns, unknowns), ociBuild("x", unknowns), sbomLines(t, "docker", "qits/x", unknowns),
	) {
		if !after[stays] {
			t.Errorf("must stand: %s", stays)
		}
	}
	for coordinate, times := range map[string]int{
		"docs @changelog/x-service": 1, "docs @contracts/x": 1, "maven " + group + ":" + xgm: 1, "npm " + npmXgm: 1,
		"docker qits/x": 2, // the image tag and its SBOM
	} {
		line := `level=WARN msg="application purge of x keeps ` + coordinate + " " + unknowns + `: no project is recorded for its publisher x-service"`
		if got := strings.Count(log.String(), line); got != times {
			t.Errorf("%d WARN lines %q, want %d, in:\n%s", got, line, times, log.String())
		}
	}
}

// Whose a docs version is: the metadata's repository wins over the release
// origin, and the origin lends its project only to the repository it names.
func TestTheProjectOfADocsVersion(t *testing.T) {
	const site = "@contracts/x"
	for _, c := range []struct {
		name                         string
		metaRepository, metaProject  string
		originRepository, originProj string
		goes, warned                 bool
	}{
		{"both in the metadata, no origin", "x-service", "alpha", "", "", true, false},
		{"both in the metadata win over the origin", "x-service", "alpha", "x-service", "beta", true, false},
		{"another project in the metadata wins over the origin", "x-service", "beta", "x-service", "alpha", false, false},
		{"no project in the metadata: the origin of the same repository says it", "x-service", "", "x-service", "alpha", true, false},
		{"no project in the metadata: the origin says another", "x-service", "", "x-service", "beta", false, false},
		{"no project in the metadata: the origin names another repository", "x-service", "", "other", "alpha", false, true},
		{"no project anywhere", "x-service", "", "x-service", "", false, true},
		{"no project in the metadata and no origin", "x-service", "", "", "", false, true},
		{"another repository in the metadata", "other", "alpha", "x-service", "alpha", false, false},
		{"only the origin", "", "", "x-service", "alpha", true, false},
		{"only the origin, of another project", "", "", "x-service", "beta", false, false},
		{"a project in the metadata without a repository: both come from the origin", "", "alpha", "x-service", "beta", false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := start(t, FamilyWith(noGrace()))
			var log bytes.Buffer
			w.env.Deps.Log = slog.New(slog.NewTextHandler(&log, nil))
			w.siteOf(site, v1, c.metaRepository, c.metaProject)
			if c.originRepository != "" {
				w.originOf("docs", site, v1, c.originRepository, c.originProj)
			}
			want := []string{}
			if c.goes {
				want = []string{"docs docs @contracts/x [2100.1.0]"}
			}
			equal(t, "the report", w.removed("x", purgeAlpha), want)
			if warned := strings.Contains(log.String(), "no project is recorded for its publisher x-service"); warned != c.warned {
				t.Errorf("warned = %v, want %v:\n%s", warned, c.warned, log.String())
			}
		})
	}
}

// Java: anOddNameOrBodyIsRefusedBeforeAnythingIsRemoved. The messages are
// the Java service's, letter for letter, but for the project; for a body that is not JSON the
// tail is Go's parser message.
func TestAnOddNameOrBodyIsRefusedBeforeAnythingIsRemoved(t *testing.T) {
	w := start(t, FamilyWith(noGrace()))
	seed(w, seedOptions{})
	before := w.state()
	const bodyMust = `the purge request body must be {"project":"<slug>","repositories":["<repository>",…]}: `
	for _, c := range []struct{ application, body, message string }{
		{"x", `{"project":"qits","repositories":[""]}`, "the repository to purge must match [a-z0-9][a-z0-9-]*, got ''"},
		{"x", `{"project":"qits","repositories":["X-Service"]}`, "the repository to purge must match [a-z0-9][a-z0-9-]*, got 'X-Service'"},
		{"x", `{"project":"qits","repositories":["-x"]}`, "the repository to purge must match [a-z0-9][a-z0-9-]*, got '-x'"},
		{"x", `{"project":"qits","repositories":["x-service","x_frontend"]}`, "the repository to purge must match [a-z0-9][a-z0-9-]*, got 'x_frontend'"},
		{"x", `{"project":"qits","repositories":"x-service"}`, bodyMust + "repositories is not an array"},
		{"x", `{"project":"qits","repositories":["x-service",7]}`, bodyMust + "every repository must be a string"},
		{"x", `["x-service"]`, bodyMust + "not an object"},
		{"x", `"x-service"`, bodyMust + "not an object"},
		{"x", `null`, bodyMust + "not an object"},
		{"x", "not json", bodyMust + "invalid character 'o' in literal null (expecting 'u')"},
		{"x", `{"project":"qits","repositories":["x-service"]`, bodyMust + "unexpected end of JSON input"},
		// The project is required, whatever else the body names (qits-5116).
		{"x", "", bodyMust + "it is empty"},
		{"x", "  \n", bodyMust + "it is empty"},
		{"x", "{}", bodyMust + "project is missing"},
		{"x", `{"repositories":["x-service"]}`, bodyMust + "project is missing"},
		{"x", `{"repositories":[]}`, bodyMust + "project is missing"},
		{"x", `{"project":null,"repositories":["x-service"]}`, bodyMust + "project is missing"},
		{"x", `{"project":7,"repositories":["x-service"]}`, bodyMust + "project is not a string"},
		{"x", `{"project":["qits"],"repositories":["x-service"]}`, bodyMust + "project is not a string"},
		{"x", `{"project":"","repositories":["x-service"]}`, "the project to purge must match [a-z0-9][a-z0-9-]*, got ''"},
		{"x", `{"project":" ","repositories":["x-service"]}`, "the project to purge must match [a-z0-9][a-z0-9-]*, got ' '"},
		{"x", `{"project":"Qits","repositories":["x-service"]}`, "the project to purge must match [a-z0-9][a-z0-9-]*, got 'Qits'"},
		{"x", `{"project":"-x","repositories":[]}`, "the project to purge must match [a-z0-9][a-z0-9-]*, got '-x'"},
		// The application is checked before the project and the repositories.
		{"X", `{"project":"-x"}`, "the application to purge must match [a-z0-9][a-z0-9-]*, got 'X'"},
		{"X", `{"project":"qits","repositories":["-x"]}`, "the application to purge must match [a-z0-9][a-z0-9-]*, got 'X'"},
		{"x.y", both, "the application to purge must match [a-z0-9][a-z0-9-]*, got 'x.y'"},
		{"-x", both, "the application to purge must match [a-z0-9][a-z0-9-]*, got '-x'"},
		// The body is checked before the application.
		{"X", "not json", bodyMust + "invalid character 'o' in literal null (expecting 'u')"},
	} {
		res, body := w.purge(c.application, c.body)
		if res.StatusCode != 400 || res.Header.Get("Content-Type") != "application/json" {
			t.Errorf("%s %q: %d %s %s", c.application, c.body, res.StatusCode, res.Header.Get("Content-Type"), body)
		}
		// The body as it is on the wire: "<" and "…" are not escaped.
		quoted := strings.NewReplacer(`"`, `\"`).Replace(c.message)
		if body != `{"message":"`+quoted+`"}` {
			t.Errorf("%s %q:\n got %s\nwant %s", c.application, c.body, body, `{"message":"`+quoted+`"}`)
		}
	}
	equal(t, "nothing went", minus(before, w.state()), []string{})
}

// The purge holds the lock of the GC sweep. A held lock makes the call
// wait; it goes on when the lock is free in time, and answers 503 with
// Retry-After when it is not.
func TestOnePurgeOrSweepAtATime(t *testing.T) {
	s := noGrace()
	w := start(t, family(&service{fixed: &s, wait: 1500 * time.Millisecond, every: 50 * time.Millisecond}))
	seed(w, seedOptions{})
	before := w.state()
	hold := func() func() {
		t.Helper()
		release, ok, err := app.Lock(context.Background(), w.env.Pool, engine.SweepLock)
		if err != nil || !ok {
			t.Fatalf("taking the sweep lock: %v %v", ok, err)
		}
		return release
	}

	release := hold()
	began := time.Now()
	res, body := w.purge("x", both)
	waited := time.Since(began)
	release()
	if res.StatusCode != 503 || res.Header.Get("Retry-After") != "30" || !strings.HasPrefix(body, `{"message":"a garbage collection sweep or another purge is running`) {
		t.Fatalf("with the lock held: %d Retry-After=%q %s", res.StatusCode, res.Header.Get("Retry-After"), body)
	}
	if waited < 1400*time.Millisecond {
		t.Errorf("the call answered after %s: it must wait for the lock first", waited)
	}
	equal(t, "a 503 removes nothing", minus(before, w.state()), []string{})

	// A request that names no repository removes nothing and needs no lock.
	release = hold()
	if res, body := w.purge("x", `{"project":"qits"}`); res.StatusCode != 200 {
		t.Errorf("naming no repository with the lock held: %d %s", res.StatusCode, body)
	}

	// The lock is released while the call waits: the purge runs.
	time.AfterFunc(400*time.Millisecond, release)
	began = time.Now()
	got := w.removed("x", both)
	if waited := time.Since(began); waited < 350*time.Millisecond {
		t.Errorf("the purge ran after %s, while the lock was held", waited)
	}
	if len(got) != 9 {
		t.Errorf("the purge after the wait removed %d packages, want 9: %v", len(got), got)
	}
	// The purge gave the lock back.
	hold()()
}

// An image younger than the GC grace period: its tags go, its manifests
// and layers stay (oci.Collect keeps them: a push may be in flight), and
// the report says only what went. This is a difference from the Java
// service, which had no grace in the purge and never removed a byte.
func TestAnImageWithinTheGracePeriodKeepsItsManifests(t *testing.T) {
	w := start(t, FamilyWith(withDefaultPins(settings.Defaults(testkit.Domain))))
	w.image("x", v1, "x")
	w.origin("docker", "qits/x", v1, "x-service")
	before := w.state()
	equal(t, "the report", w.removed("x", onlyXService), []string{"oci qits x [2100.1.0]"})
	after := w.state()
	equal(t, "what went", minus(before, after), lines(ociTag("x", v1, "x")))
	// The image has no tag now, so nothing attributes its manifests.
	equal(t, "the second purge", w.removed("x", onlyXService), []string{})
	equal(t, "the second purge removes nothing", minus(after, w.state()), []string{})
}

// What the purge never touches, and the rest of the SBOM rules: the
// document of a daemon <A> or <R> goes, a Go module's document never does,
// the npm names of the application go by their publisher, and a document
// goes although its artifact is not in the store.
func TestSbomsOfDaemonsNpmAndGo(t *testing.T) {
	w := start(t, FamilyWith(noGrace()))
	for _, c := range [][3]string{
		{"daemon", "qits-x", "x-daemon"}, {"daemon", "x-daemon", "x-daemon"}, {"daemon", "qits-x-other", "x-daemon"},
		{"go", "qits-x", "x-daemon"}, {"go", "x-daemon", "x-daemon"},
		{"npm", "@qits/x", "x-daemon"}, {"npm", "@qits/qits-x", "x-daemon"}, {"npm", "@qits/x-golden-masters", "x-daemon"},
		{"npm", "@qits/x-daemon", "x-daemon"}, {"npm", "@other/x", "x-daemon"}, {"npm", "x", "x-daemon"},
		{"maven", group + ":qits-x", "x-daemon"}, {"maven", group + ".x:qits-x", "x-daemon"}, {"maven", "com.example:qits-x", "x-daemon"},
		{"docker", "qits/qits-x", "x-daemon"}, {"docker", "other/qits-x", "x-daemon"}, {"docker", "qits/x-daemon", "x-daemon"},
		// Named by the rules, but another repository published it.
		{"daemon", "qits-x", "someone-else"},
	} {
		version := v1
		if c[2] != "x-daemon" {
			version = v2
		}
		w.sbom(c[0], c[1], version)
		w.origin(c[0], c[1], version, c[2])
	}
	before := w.state()
	equal(t, "the report", w.removed("qits-x", `{"project":"qits","repositories":["x-daemon"]}`), []string{
		"sbom sboms daemon/qits-x [2100.1.0]",
		"sbom sboms daemon/x-daemon [2100.1.0]",
		"sbom sboms docker/qits/qits-x [2100.1.0]",
		"sbom sboms maven/eu.wohlben.qits:qits-x [2100.1.0]",
		"sbom sboms npm/@qits/qits-x [2100.1.0]",
		"sbom sboms npm/@qits/x [2100.1.0]",
		"sbom sboms npm/@qits/x-daemon [2100.1.0]",
		"sbom sboms npm/@qits/x-golden-masters [2100.1.0]",
	})
	equal(t, "what went", minus(before, w.state()), lines(
		sbomLines(t, "daemon", "qits-x", v1), sbomLines(t, "daemon", "x-daemon", v1), sbomLines(t, "docker", "qits/qits-x", v1),
		sbomLines(t, "maven", group+":qits-x", v1), sbomLines(t, "npm", "@qits/qits-x", v1), sbomLines(t, "npm", "@qits/x", v1),
		sbomLines(t, "npm", "@qits/x-daemon", v1), sbomLines(t, "npm", "@qits/x-golden-masters", v1),
	))
}

// A bad GC setting stops the start: Family.Start returns it.
func TestABadSettingStopsTheStart(t *testing.T) {
	t.Setenv("QITS_ARTIFACTS_GC_BLOB_GRACE_PERIOD", "soon")
	if err := Family().Start(context.Background(), &app.Deps{}); err == nil {
		t.Fatal("Start must return the bad setting")
	}
	if err := FamilyWith(noGrace()).Start(context.Background(), &app.Deps{}); err != nil {
		t.Fatal(err)
	}
}

// pinnedBy is the GC settings of noGrace with a maintenance source that
// answers the given pins.
func pinnedBy(t testing.TB, pins ...maintenancePin) settings.Settings {
	s := noGrace()
	s.Maintenance.BaseURL = maintenance(t, http.StatusOK, pins...)
	return s
}

func via(text string) *string { return &text }

// qits-3832: the purge of qits-idp took @qits/idp-golden-masters
// 2026.1209.123506 while qits-landing-app's main still pinned it as a
// devDependency, and the landing app's next release could not build. A
// version a repository's main pins stays, though its publisher is named,
// and so does its tag; everything else of the application still goes.
func TestAnNpmDevDependencyAMainStillPinsStays(t *testing.T) {
	w := start(t, FamilyWith(pinnedBy(t, maintenancePin{
		// maintenance serves a devDependency of package.json like any other
		// pin: the row names the manifest, not the dependency kind.
		Ecosystem: "npm", Name: npmXgm, Version: v1, Repository: "consumer-app", Manifest: "package.json",
	})))
	seed(w, seedOptions{})
	before := w.state()

	equal(t, "the report", w.removed("x", both), []string{
		"docs docs @changelog/x-service [2100.1.0, 2100.2.0]",
		"docs docs @changelog/z-thing [2100.1.0]",
		"docs docs @contracts/x [2100.1.0]",
		"maven maven eu.wohlben.qits:x-golden-masters [2100.1.0, 2100.2.0]",
		"maven maven eu.wohlben.qits:x-service-pacts-y-service [2100.1.0]",
		"oci qits x [2100.1.0, manifest x]",
		"sbom sboms docker/qits/x [2100.1.0]",
		"sbom sboms maven/eu.wohlben.qits:x-golden-masters [2100.1.0]",
	})
	after := w.state()
	for _, stays := range lines(w.npmLines(npmXgm, v1),
		[]string{"row npm-tag " + npmXgm + " latest=" + v1, "row npm-hash " + npmXgm + "@" + v1}) {
		if !after[stays] {
			t.Errorf("the pinned version must stand: %s", stays)
		}
	}
	equal(t, "no tombstone for a version that stays", minus(after, before), []string{})
}

// The other families keep a pinned version the same way: a maven artifact
// a deployed or rollback release pins (served by maintenance with a refs/tags
// manifest), an image tag a manifest pins, and the SBOMs that describe
// them. The artifact-level files stay while a version does.
func TestAMavenVersionAndAnImageTagStillPinnedStayWithTheirSboms(t *testing.T) {
	w := start(t, FamilyWith(pinnedBy(t,
		maintenancePin{Ecosystem: "maven", Name: group + ":" + xgm, Version: v1, Repository: "consumer-service",
			Manifest: "refs/tags/2100.1.0", Via: via("release 2100.1.0 (deployed or rollback)")},
		maintenancePin{Ecosystem: "docker", Name: "qits/x", Version: v1, Repository: "consumer-oci", Manifest: "Dockerfile"},
	)))
	seed(w, seedOptions{})

	equal(t, "the report", w.removed("x", both), []string{
		"docs docs @changelog/x-service [2100.1.0, 2100.2.0]",
		"docs docs @changelog/z-thing [2100.1.0]",
		"docs docs @contracts/x [2100.1.0]",
		"maven maven eu.wohlben.qits:x-golden-masters [2100.2.0]",
		"maven maven eu.wohlben.qits:x-service-pacts-y-service [2100.1.0]",
		"npm npm @qits/x-golden-masters [2100.1.0]",
	})
	after := w.state()
	for _, stays := range lines(
		mavenLines(t, mavenPath(group, xgm, v1, ".pom")), mavenLines(t, mavenPath(group, xgm, v1, ".jar")),
		mavenLines(t, "eu/wohlben/qits/x-golden-masters/maven-metadata.xml.sha1"),
		[]string{"row maven-hash " + group + ":" + xgm + "@" + v1},
		ociTag("x", v1, "x"), ociBuild("x", "x"),
		sbomLines(t, "docker", "qits/x", v1), sbomLines(t, "maven", group+":"+xgm, v1),
	) {
		if !after[stays] {
			t.Errorf("must stand: %s", stays)
		}
	}
}

// When maintenance cannot say what is pinned, nothing is removed: the
// purge answers 503 with Retry-After, and a later call does the work.
func TestUnansweredPinsRemoveNothing(t *testing.T) {
	for _, c := range []struct {
		name string
		base func(t testing.TB) string
	}{
		{"a 503", func(t testing.TB) string { return maintenance(t, http.StatusServiceUnavailable) }},
		{"an empty set", func(t testing.TB) string { return maintenance(t, http.StatusOK) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := noGrace()
			s.Maintenance.BaseURL = c.base(t)
			w := start(t, FamilyWith(s))
			seed(w, seedOptions{})
			before := w.state()
			res, body := w.purge("x", both)
			if res.StatusCode != 503 || res.Header.Get("Retry-After") != "30" ||
				!strings.HasPrefix(body, `{"message":"the dependency pins could not be read, so nothing of x was removed: `) {
				t.Fatalf("%d Retry-After=%q %s", res.StatusCode, res.Header.Get("Retry-After"), body)
			}
			after := w.state()
			equal(t, "nothing went", minus(before, after), []string{})
			equal(t, "nothing came", minus(after, before), []string{})
		})
	}
}

// The contract state "an application with published artifacts" runs the
// purge with no qits-maintenance of its own, so its step (contractstates.go)
// points this service instance at stateMaintenance, whose one pin names
// nothing an application publishes: the recorded purge removes what it
// always did. Without the step the purge fails closed.
func TestTheContractStateMaintenanceKeepsNothing(t *testing.T) {
	s := noGrace()
	s.Maintenance.BaseURL = "http://localhost:1/maintenance/api"
	s.Maintenance.Timeout = 2 * time.Second
	w := start(t, FamilyWith(s))
	seed(w, seedOptions{})
	if res, body := w.purge("x", both); res.StatusCode != 503 {
		t.Fatalf("without the state's maintenance: %d %s", res.StatusCode, body)
	}

	base, err := stateMaintenance()
	if err != nil {
		t.Fatal(err)
	}
	Configure(w.env.Deps, func(s *settings.Settings) { s.Maintenance.BaseURL = base })
	equal(t, "the report", w.removed("x", both), []string{
		"docs docs @changelog/x-service [2100.1.0, 2100.2.0]",
		"docs docs @changelog/z-thing [2100.1.0]",
		"docs docs @contracts/x [2100.1.0]",
		"maven maven eu.wohlben.qits:x-golden-masters [2100.1.0, 2100.2.0]",
		"maven maven eu.wohlben.qits:x-service-pacts-y-service [2100.1.0]",
		"npm npm @qits/x-golden-masters [2100.1.0]",
		"oci qits x [2100.1.0, manifest x]",
		"sbom sboms docker/qits/x [2100.1.0]",
		"sbom sboms maven/eu.wohlben.qits:x-golden-masters [2100.1.0]",
	})
}
