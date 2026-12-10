package mavengc

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
)

// The walk itself, over a store in memory: the port of MavenKeepClosureTest.
// Each case names the Java test it is.

const g = "eu.wohlben.qits"

// c is artifact:version in the fixture's one group.
func c(artifactAndVersion string) string { return g + ":" + artifactAndVersion }

// memory is a store in memory.
type memory struct {
	t              *testing.T
	poms, sboms    map[string][]byte
	descriptors    map[string][]byte
	unreadable     map[string]bool
	unreadableJars map[string]bool
	hosted         map[string]struct{}
}

func newMemory(t *testing.T) *memory {
	return &memory{t: t, poms: map[string][]byte{}, sboms: map[string][]byte{}, descriptors: map[string][]byte{},
		unreadable: map[string]bool{}, unreadableJars: map[string]bool{}, hosted: map[string]struct{}{}}
}

func (m *memory) Pom(coordinate string) ([]byte, bool, error) {
	if m.unreadable[coordinate] {
		return nil, true, errors.New("blob missing")
	}
	data, has := m.poms[coordinate]
	return data, has, nil
}

func (m *memory) SBOM(coordinate string) ([]byte, bool, error) {
	data, has := m.sboms[coordinate]
	return data, has, nil
}

func (m *memory) Descriptor(coordinate string) ([]byte, bool, error) {
	if m.unreadableJars[coordinate] {
		return nil, false, errors.New("jar blob missing")
	}
	data, has := m.descriptors[coordinate]
	return data, has, nil
}

func (m *memory) host(coordinates ...string) {
	for _, coordinate := range coordinates {
		m.hosted[c(coordinate)] = struct{}{}
	}
}

func (m *memory) pom(coordinate, body string) {
	artifact, version, _ := strings.Cut(coordinate, ":")
	m.poms[c(coordinate)] = []byte(`<?xml version="1.0"?><project xmlns="http://maven.apache.org/POM/4.0.0">` +
		"<groupId>" + g + "</groupId><artifactId>" + artifact + "</artifactId><version>" + version + "</version>" + body + "</project>")
}

func (m *memory) sbom(coordinate string, purls ...string) {
	var components []string
	for _, p := range purls {
		components = append(components, `{"purl":"`+p+`"}`)
	}
	m.sboms[c(coordinate)] = []byte(`{"bomFormat":"CycloneDX","specVersion":"1.5","components":[` + strings.Join(components, ",") + `]}`)
}

func (m *memory) descriptor(coordinate, properties string) {
	m.descriptors[c(coordinate)] = []byte(properties)
}

func seedsOf(coordinates ...string) map[string]struct{} {
	out := map[string]struct{}{}
	for _, coordinate := range coordinates {
		out[c(coordinate)] = struct{}{}
	}
	return out
}

func (m *memory) walk(seeds ...string) (*Closed, *Incomplete) {
	return From(seedsOf(seeds...), m.hosted, m)
}

func (m *memory) closed(seeds ...string) map[string]string {
	m.t.Helper()
	closed, incomplete := m.walk(seeds...)
	if incomplete != nil {
		m.t.Fatalf("incomplete at %s: %s", incomplete.Coordinate, incomplete.Reason)
	}
	if len(closed.Broken) > 0 {
		m.t.Fatalf("broken: %+v", closed.Broken)
	}
	return closed.Reached
}

// incomplete is the first place the walk could not read: the stop of a
// walk past its limit, or else the first broken coordinate.
func (m *memory) incomplete(seeds ...string) *Incomplete {
	m.t.Helper()
	closed, incomplete := m.walk(seeds...)
	if incomplete != nil {
		return incomplete
	}
	if len(closed.Broken) == 0 {
		m.t.Fatalf("closed: %v", closed.Reached)
	}
	return &closed.Broken[0].Incomplete
}

func purl(artifact, version string) string {
	return "pkg:maven/" + g + "/" + artifact + "@" + version + "?type=jar"
}

func parent(artifact, version string) string {
	return "<parent><groupId>" + g + "</groupId><artifactId>" + artifact + "</artifactId><version>" + version + "</version></parent>"
}

func dependency(artifact, version, scope string) string {
	out := "<dependency><groupId>" + g + "</groupId><artifactId>" + artifact + "</artifactId><version>" + version + "</version>"
	if scope != "" {
		out += "<scope>" + scope + "</scope>"
	}
	return out + "</dependency>"
}

func versionless(artifact string) string {
	return "<dependency><groupId>" + g + "</groupId><artifactId>" + artifact + "</artifactId></dependency>"
}

func equalMap(t *testing.T, got, want map[string]string) {
	t.Helper()
	if !maps.Equal(got, want) {
		t.Errorf("reached:\n got %v\nwant %v", got, want)
	}
}

func keys(m map[string]string) []string {
	out := slices.Collect(maps.Keys(m))
	slices.Sort(out)
	return out
}

func contains(t *testing.T, text, part string) {
	t.Helper()
	if !strings.Contains(text, part) {
		t.Errorf("%q does not contain %q", text, part)
	}
}

func TestClosure(t *testing.T) {
	cases := []struct {
		name string
		run  func(t *testing.T, m *memory)
	}{
		{"aVersionNamedInASeedsSbomIsReachedAndAPomDependencyBesideItIsNot", func(t *testing.T, m *memory) {
			// With a document, the document IS the dependency set. The
			// pom's own dependencies are only read for a coordinate with
			// no document.
			m.host("app:1.0.0", "lib:1.0.0", "lib:0.9.0")
			m.pom("app:1.0.0", dependency("lib", "0.9.0", ""))
			m.sbom("app:1.0.0", purl("lib", "1.0.0"), purl("external", "4.2"))
			m.pom("lib:1.0.0", "")
			equalMap(t, m.closed("app:1.0.0"), map[string]string{c("lib:1.0.0"): NamedBySBOM + c("app:1.0.0")})
		}},
		{"theParentOfACoordinateWithAnSbomIsStillFollowed", func(t *testing.T, m *memory) {
			// No SBOM lists a parent: it is an input of the pom.
			m.host("qits-githost-events:2026.910.103045", "qits-githost:2026.910.103045")
			m.pom("qits-githost-events:2026.910.103045", parent("qits-githost", "2026.910.103045"))
			m.sbom("qits-githost-events:2026.910.103045")
			m.pom("qits-githost:2026.910.103045", "")
			reached := m.closed("qits-githost-events:2026.910.103045")
			if got, want := reached[c("qits-githost:2026.910.103045")], ParentOf+c("qits-githost-events:2026.910.103045"); got != want {
				t.Errorf("got %q, want %q", got, want)
			}
		}},
		{"anImportScopedBomIsFollowedAndAPlainManagedVersionIsNot", func(t *testing.T, m *memory) {
			m.host("app:1.0.0", "bom:1.0.0", "managed:1.0.0")
			m.pom("app:1.0.0", "<dependencyManagement><dependencies>"+
				strings.Replace(dependency("bom", "1.0.0", "import"), "</dependency>", "<type>pom</type></dependency>", 1)+
				dependency("managed", "1.0.0", "")+
				"</dependencies></dependencyManagement>")
			m.sbom("app:1.0.0")
			m.pom("bom:1.0.0", "")
			equalMap(t, m.closed("app:1.0.0"), map[string]string{c("bom:1.0.0"): ImportedBy + c("app:1.0.0")})
		}},
		{"aCoordinateWithNoSbomFollowsItsNonTestPomDependencies", func(t *testing.T, m *memory) {
			m.host("app:1.0.0", "compiled:1.0.0", "runtime:1.0.0", "provided:1.0.0", "tested:1.0.0", "managed:2.0.0")
			m.pom("app:1.0.0", "<dependencyManagement><dependencies>"+dependency("managed", "2.0.0", "")+
				"</dependencies></dependencyManagement><dependencies>"+
				dependency("compiled", "1.0.0", "")+
				dependency("runtime", "1.0.0", "runtime")+
				dependency("provided", "1.0.0", "provided")+
				dependency("tested", "1.0.0", "test")+
				versionless("managed")+
				"</dependencies>")
			for _, leaf := range []string{"compiled:1.0.0", "runtime:1.0.0", "provided:1.0.0", "managed:2.0.0"} {
				m.pom(leaf, "")
			}
			reached := m.closed("app:1.0.0")
			rule := DependencyOf + c("app:1.0.0") + WhichHasNoSBOM
			for _, leaf := range []string{"compiled:1.0.0", "runtime:1.0.0", "provided:1.0.0", "managed:2.0.0"} {
				if reached[c(leaf)] != rule {
					t.Errorf("%s: %q", leaf, reached[c(leaf)])
				}
			}
			if _, has := reached[c("tested:1.0.0")]; has {
				t.Error("a test dependency is not a build input")
			}
		}},
		{"theWalkRunsToAFixpointAcrossTwoHopsAndThroughACycle", func(t *testing.T, m *memory) {
			// app's SBOM names lib; lib has no SBOM, so its pom names
			// deep; deep's parent is app again.
			m.host("app:1.0.0", "lib:1.0.0", "deep:1.0.0")
			m.pom("app:1.0.0", "")
			m.sbom("app:1.0.0", purl("lib", "1.0.0"))
			m.pom("lib:1.0.0", "<dependencies>"+dependency("deep", "1.0.0", "")+"</dependencies>")
			m.pom("deep:1.0.0", parent("app", "1.0.0"))
			equalMap(t, m.closed("app:1.0.0"), map[string]string{
				c("lib:1.0.0"):  NamedBySBOM + c("app:1.0.0"),
				c("deep:1.0.0"): DependencyOf + c("lib:1.0.0") + WhichHasNoSBOM,
				// A seed that an edge reaches reports the edge.
				c("app:1.0.0"): ParentOf + c("deep:1.0.0"),
			})
		}},
		{"projectVersionAndTheOwnPropertiesResolveAndAnExternalPropertyIsNoGap", func(t *testing.T, m *memory) {
			m.host("app:1.0.0", "sibling:1.0.0", "lib:3.0.0")
			m.pom("app:1.0.0", "<properties><lib.version>3.0.0</lib.version></properties><dependencies>"+
				dependency("sibling", "${project.version}", "")+
				dependency("lib", "${lib.version}", "")+
				"<dependency><groupId>org.external</groupId><artifactId>x</artifactId><version>${inherited.version}</version></dependency>"+
				"</dependencies>")
			m.pom("sibling:1.0.0", "")
			m.pom("lib:3.0.0", "")
			if got := keys(m.closed("app:1.0.0")); !slices.Equal(got, []string{c("lib:3.0.0"), c("sibling:1.0.0")}) {
				t.Errorf("reached %v", got)
			}
		}},
		{"externalCoordinatesFallOutAndAnAbsentVersionOfAHostedArtifactIsSimplyNotKept", func(t *testing.T, m *memory) {
			m.host("app:1.0.0", "lib:2.0.0")
			m.pom("app:1.0.0", "")
			m.sbom("app:1.0.0", purl("lib", "1.0.0"), "pkg:maven/org.external/thing@1.0")
			equalMap(t, m.closed("app:1.0.0"), map[string]string{})
		}},
		{"aVersionlessDependencyTakesTheVersionItsStoredParentManagesThroughAParentProperty", func(t *testing.T, m *memory) {
			// The live shape from before poms were flattened: the child
			// names qits-eventstream with no version, and its parent
			// manages it through a property the parent defines.
			m.host("qits-githost-events:2026.910.103045", "qits-githost:2026.910.103045",
				"qits-eventstream:2026.910.64632", "qits-eventstream:2026.920.1")
			m.pom("qits-githost-events:2026.910.103045", parent("qits-githost", "2026.910.103045")+
				"<dependencies><dependency><groupId>${project.groupId}</groupId><artifactId>qits-eventstream</artifactId></dependency></dependencies>")
			m.pom("qits-githost:2026.910.103045",
				"<properties><qits.eventstream.version>2026.910.64632</qits.eventstream.version></properties><dependencyManagement><dependencies>"+
					dependency("qits-eventstream", "${qits.eventstream.version}", "")+
					dependency("qits-githost-events", "${project.version}", "")+
					"</dependencies></dependencyManagement>")
			m.pom("qits-eventstream:2026.910.64632", "")
			reached := m.closed("qits-githost-events:2026.910.103045")
			if got, want := reached[c("qits-eventstream:2026.910.64632")], DependencyOf+c("qits-githost-events:2026.910.103045")+WhichHasNoSBOM; got != want {
				t.Errorf("got %q, want %q", got, want)
			}
			if _, has := reached[c("qits-eventstream:2026.920.1")]; has {
				t.Error("the other version is not reached")
			}
		}},
		{"aChildPropertyOverridesTheParentsAndAnInheritedProjectVersionIsTheChilds", func(t *testing.T, m *memory) {
			m.host("child:2.0.0", "parent:1.0.0", "lib:9.0.0", "lib:8.0.0", "sibling:2.0.0", "sibling:1.0.0")
			m.pom("child:2.0.0", parent("parent", "1.0.0")+
				"<properties><lib.version>9.0.0</lib.version></properties><dependencies>"+
				versionless("lib")+versionless("sibling")+"</dependencies>")
			m.pom("parent:1.0.0", "<properties><lib.version>8.0.0</lib.version></properties><dependencyManagement><dependencies>"+
				dependency("lib", "${lib.version}", "")+
				dependency("sibling", "${project.version}", "")+
				"</dependencies></dependencyManagement>")
			m.pom("lib:9.0.0", "")
			m.pom("sibling:2.0.0", "")
			reached := m.closed("child:2.0.0")
			for coordinate, want := range map[string]bool{"lib:9.0.0": true, "sibling:2.0.0": true, "lib:8.0.0": false, "sibling:1.0.0": false} {
				if _, has := reached[c(coordinate)]; has != want {
					t.Errorf("%s reached=%v, want %v: %v", coordinate, has, want, reached)
				}
			}
		}},
		{"aVersionlessDependencyCanBeManagedByAStoredImportedBom", func(t *testing.T, m *memory) {
			m.host("app:1.0.0", "bom:1.0.0", "lib:3.0.0")
			m.pom("app:1.0.0", "<dependencyManagement><dependencies>"+dependency("bom", "1.0.0", "import")+
				"</dependencies></dependencyManagement><dependencies>"+versionless("lib")+"</dependencies>")
			m.pom("bom:1.0.0", "<dependencyManagement><dependencies>"+dependency("lib", "3.0.0", "")+"</dependencies></dependencyManagement>")
			m.pom("lib:3.0.0", "")
			equalMap(t, m.closed("app:1.0.0"), map[string]string{
				c("bom:1.0.0"): ImportedBy + c("app:1.0.0"),
				c("lib:3.0.0"): DependencyOf + c("app:1.0.0") + WhichHasNoSBOM,
			})
		}},
		{"aVersionlessHostedDependencyWhoseParentIsNotStoredIsIncomplete", func(t *testing.T, m *memory) {
			// The parent artifact is stored but that version of it is
			// gone, so nothing here can say what it managed.
			m.host("app:1.0.0", "parent:2.0.0", "lib:1.0.0")
			m.pom("app:1.0.0", parent("parent", "1.0.0")+"<dependencies>"+versionless("lib")+"</dependencies>")
			incomplete := m.incomplete("app:1.0.0")
			if incomplete.Coordinate != c("app:1.0.0") {
				t.Errorf("coordinate %q", incomplete.Coordinate)
			}
			if want := "its dependency " + c("lib:(no version)") + " has a version this rule cannot resolve"; incomplete.Reason != want {
				t.Errorf("reason %q, want %q", incomplete.Reason, want)
			}
		}},
		{"aParentThatIsNotXmlIsReachedAsADeadEndButCannotSupplyAVersion", func(t *testing.T, m *memory) {
			m.host("app:1.0.0", "parent:1.0.0", "lib:1.0.0")
			m.pom("app:1.0.0", parent("parent", "1.0.0"))
			m.poms[c("parent:1.0.0")] = []byte("x")
			closed, incomplete := m.walk("app:1.0.0")
			if incomplete != nil {
				t.Fatal(incomplete)
			}
			equalMap(t, closed.Reached, map[string]string{c("parent:1.0.0"): ParentOf + c("app:1.0.0")})
			if _, dead := closed.DeadEnds[c("parent:1.0.0")]; !dead || len(closed.DeadEnds) != 1 {
				t.Errorf("dead ends %v", closed.DeadEnds)
			}
			// A stored dependency whose version only that parent could
			// have managed is still unknown.
			m.pom("app:1.0.0", parent("parent", "1.0.0")+"<dependencies>"+versionless("lib")+"</dependencies>")
			contains(t, m.incomplete("app:1.0.0").Reason, "cannot resolve")
		}},
		{"anUnreadablePomStopsTheWalkAtTheCoordinateItBelongsTo", func(t *testing.T, m *memory) {
			m.host("app:1.0.0", "lib:1.0.0")
			m.pom("app:1.0.0", "")
			m.sbom("app:1.0.0", purl("lib", "1.0.0"))
			m.unreadable[c("lib:1.0.0")] = true
			incomplete := m.incomplete("app:1.0.0")
			if incomplete.Coordinate != c("lib:1.0.0") || incomplete.Reason != "its pom could not be read (blob missing)" {
				t.Errorf("%+v", incomplete)
			}
		}},
		{"aPomThatIsNotXmlIsADeadEndThatFollowsNothingAndFailsNothing", func(t *testing.T, m *memory) {
			// eu:probe:1's shape: the pom is the byte "x". Not even its
			// SBOM's components are followed.
			m.host("probe:1", "lib:1.0.0", "app:1.0.0")
			m.poms[c("probe:1")] = []byte("x")
			m.sbom("probe:1", purl("lib", "1.0.0"))
			m.pom("app:1.0.0", "")
			closed, incomplete := m.walk("probe:1", "app:1.0.0")
			if incomplete != nil {
				t.Fatal(incomplete)
			}
			equalMap(t, closed.Reached, map[string]string{})
			if _, dead := closed.DeadEnds[c("probe:1")]; !dead || len(closed.DeadEnds) != 1 {
				t.Errorf("dead ends %v", closed.DeadEnds)
			}
		}},
		{"aReachedCoordinateWithNoPomRowIsIncomplete", func(t *testing.T, m *memory) {
			m.host("app:1.0.0")
			if got, want := m.incomplete("app:1.0.0").Reason, "it has no pom in this store, so its parent and imported BOMs cannot be followed"; got != want {
				t.Errorf("reason %q", got)
			}
		}},
		{"anUnresolvableParentVersionOfAHostedArtifactIsIncompleteAndOfAnExternalOneIsNot", func(t *testing.T, m *memory) {
			m.host("app:1.0.0", "parent:1.0.0")
			m.pom("app:1.0.0", parent("parent", "${revision}"))
			incomplete := m.incomplete("app:1.0.0")
			if incomplete.Coordinate != c("app:1.0.0") {
				t.Errorf("coordinate %q", incomplete.Coordinate)
			}
			if want := "its parent " + c("parent:${revision}") + " has a version this rule cannot resolve"; incomplete.Reason != want {
				t.Errorf("reason %q, want %q", incomplete.Reason, want)
			}
			m.pom("app:1.0.0", "<parent><groupId>org.external</groupId><artifactId>p</artifactId><version>${revision}</version></parent>")
			equalMap(t, m.closed("app:1.0.0"), map[string]string{})
		}},
		{"anUnresolvableDependencyOfANoSbomCoordinateIsIncomplete", func(t *testing.T, m *memory) {
			m.host("app:1.0.0", "lib:1.0.0")
			m.pom("app:1.0.0", "<dependencies>"+dependency("lib", "${lib.version}", "")+"</dependencies>")
			contains(t, m.incomplete("app:1.0.0").Reason, "dependency")
			m.pom("app:1.0.0", "<dependencies>"+dependency("lib", "[1.0,2.0)", "")+"</dependencies>")
			contains(t, m.incomplete("app:1.0.0").Reason, "cannot resolve")
			// The same reference beside an SBOM is never read, so it
			// cannot be a gap.
			m.sbom("app:1.0.0")
			equalMap(t, m.closed("app:1.0.0"), map[string]string{})
		}},
		{"anSbomThatDoesNotParseIsIncomplete", func(t *testing.T, m *memory) {
			m.host("app:1.0.0")
			m.pom("app:1.0.0", "")
			m.sboms[c("app:1.0.0")] = []byte("{")
			contains(t, m.incomplete("app:1.0.0").Reason, "its SBOM does not parse as CycloneDX JSON (")
		}},
		{"aPurlIsReadWithQualifiersAndEncodingAndOnlyWhenItIsMaven", func(t *testing.T, m *memory) {
			for purl, want := range map[string]string{
				"pkg:maven/eu.wohlben.qits/qits-blobstore@2026.901.1?type=jar": "eu.wohlben.qits:qits-blobstore:2026.901.1",
				"pkg:maven/g/a@1.0%2Bbuild#sub":                                "g:a:1.0+build",
				"pkg:npm/%40qits/angular@1.0.0":                                "",
			} {
				if got := fromPurl(purl); got != want {
					t.Errorf("fromPurl(%q) = %q, want %q", purl, got, want)
				}
			}
			named, err := sbomComponents([]byte(`{"components":[` +
				`{"purl":"pkg:npm/left-pad@1.0.0","group":"g","name":"left-pad","version":"1.0.0"},` +
				`{"group":"g","name":"no-purl","version":"2.0","components":[{"purl":"pkg:maven/g/nested@3.0"}]}]}`))
			if err != nil || !slices.Equal(named, []string{"g:no-purl:2.0", "g:nested:3.0"}) {
				t.Errorf("named %v, %v", named, err)
			}
		}},
		{"theDeploymentArtifactAKeptExtensionsDescriptorNamesIsReachedAndAnOlderOneIsNot", func(t *testing.T, m *memory) {
			// qits-2800: the jar's descriptor names the deployment
			// artifact at the same version, which no pom and no SBOM names.
			m.host("qits-eventstream:2026.1127.60632", "qits-eventstream-deployment:2026.1127.60632", "qits-eventstream-deployment:2026.1126.192104")
			m.pom("qits-eventstream:2026.1127.60632", "")
			m.sbom("qits-eventstream:2026.1127.60632", purl("external", "1.0"))
			m.pom("qits-eventstream-deployment:2026.1127.60632", "")
			m.pom("qits-eventstream-deployment:2026.1126.192104", "")
			m.descriptor("qits-eventstream:2026.1127.60632",
				"deployment-artifact="+g+"\\:qits-eventstream-deployment\\:2026.1127.60632\nrequires-quarkus-version=[3.40,)\n")
			equalMap(t, m.closed("qits-eventstream:2026.1127.60632"), map[string]string{
				c("qits-eventstream-deployment:2026.1127.60632"): DeploymentOf + c("qits-eventstream:2026.1127.60632"),
			})
		}},
		{"aDeploymentArtifactWithAClassifierAndTypeIsReadByItsGroupArtifactAndVersion", func(t *testing.T, m *memory) {
			m.host("ext:1.0", "ext-deployment:1.0")
			m.pom("ext:1.0", "")
			m.pom("ext-deployment:1.0", "")
			m.descriptor("ext:1.0", "deployment-artifact="+g+":ext-deployment::jar:1.0\n")
			if got := keys(m.closed("ext:1.0")); !slices.Equal(got, []string{c("ext-deployment:1.0")}) {
				t.Errorf("reached %v", got)
			}
		}},
		{"aDescriptorWithNoDeploymentArtifactNamesNothing", func(t *testing.T, m *memory) {
			m.host("ext:1.0", "ext-deployment:1.0")
			m.pom("ext:1.0", "")
			m.descriptor("ext:1.0", "requires-quarkus-version=[3.40,)\n")
			equalMap(t, m.closed("ext:1.0"), map[string]string{})
		}},
		{"aDeploymentArtifactThatIsNotACoordinateIsIncomplete", func(t *testing.T, m *memory) {
			// The one line that names what every consumer's build
			// resolves: not reading it is a gap, not "no edge".
			m.host("ext:1.0")
			m.pom("ext:1.0", "")
			m.descriptor("ext:1.0", "deployment-artifact=ext-deployment\n")
			gap := m.incomplete("ext:1.0")
			want := "its META-INF/quarkus-extension.properties names deployment-artifact ext-deployment, which is not groupId:artifactId:version"
			if gap.Coordinate != c("ext:1.0") || gap.Reason != want {
				t.Errorf("%+v", gap)
			}
		}},
		{"aJarThatCannotBeReadStopsTheWalkAtTheCoordinateItBelongsTo", func(t *testing.T, m *memory) {
			m.host("ext:1.0")
			m.pom("ext:1.0", "")
			m.unreadableJars[c("ext:1.0")] = true
			gap := m.incomplete("ext:1.0")
			if gap.Coordinate != c("ext:1.0") || gap.Reason != "its jar could not be read for META-INF/quarkus-extension.properties (jar blob missing)" {
				t.Errorf("%+v", gap)
			}
		}},
		{"aBrokenCoordinateKeepsItsArtifactAsAPrecautionAndTheWalkGoesOn", func(t *testing.T, m *memory) {
			m.host("app:1.0.0", "app:0.9.0", "other:1.0.0", "dep:1.0.0", "dep:0.1.0")
			m.unreadable[c("app:1.0.0")] = true
			m.pom("app:0.9.0", "")
			m.pom("other:1.0.0", "")
			m.sbom("other:1.0.0", purl("dep", "1.0.0"))
			m.pom("dep:1.0.0", "")
			closed, incomplete := m.walk("app:1.0.0", "other:1.0.0")
			if incomplete != nil {
				t.Fatal(incomplete)
			}
			equalMap(t, closed.Reached, map[string]string{c("dep:1.0.0"): NamedBySBOM + c("other:1.0.0")})
			equalMap(t, closed.Precaution, map[string]string{c("app:0.9.0"): engine.KeptAsPrecaution(c("app:1.0.0"), c("app"))})
			want := []Broken{{Incomplete{c("app:1.0.0"), "its pom could not be read (blob missing)"}, c("app:1.0.0")}}
			if !slices.Equal(closed.Broken, want) {
				t.Errorf("broken %+v", closed.Broken)
			}
		}},
		{"theEdgesFoundBeforeABreakStillCount", func(t *testing.T, m *memory) {
			// The SBOM is read before the jar: what it names stays kept.
			m.host("ext:1.0", "lib:1.0.0")
			m.pom("ext:1.0", "")
			m.sbom("ext:1.0", purl("lib", "1.0.0"))
			m.pom("lib:1.0.0", "")
			m.unreadableJars[c("ext:1.0")] = true
			closed, _ := m.walk("ext:1.0")
			equalMap(t, closed.Reached, map[string]string{c("lib:1.0.0"): NamedBySBOM + c("ext:1.0")})
			if len(closed.Broken) != 1 || closed.Broken[0].Coordinate != c("ext:1.0") {
				t.Errorf("broken %+v", closed.Broken)
			}
		}},
		{"aBrokenParentKeepsTheArtifactsOfBothTheChildAndTheParent", func(t *testing.T, m *memory) {
			m.host("app:1.0.0", "app:0.1.0", "parent:1.0.0", "parent:0.1.0")
			m.pom("app:1.0.0", parent("parent", "1.0.0"))
			m.pom("app:0.1.0", "")
			m.pom("parent:0.1.0", "")
			m.unreadable[c("parent:1.0.0")] = true
			closed, _ := m.walk("app:1.0.0")
			if len(closed.Broken) != 1 || closed.Broken[0].Coordinate != c("parent:1.0.0") || closed.Broken[0].Referrer != c("app:1.0.0") {
				t.Fatalf("broken %+v", closed.Broken)
			}
			// The broken parent is kept with its artifact; it fails again
			// when it is walked itself, and is listed once.
			if got := keys(closed.Precaution); !slices.Equal(got, []string{c("app:0.1.0"), c("parent:0.1.0"), c("parent:1.0.0")}) {
				t.Errorf("precaution %v", closed.Precaution)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { tc.run(t, newMemory(t)) })
	}
}

// The limits of the walk and of the effective model. The Java suite has no
// case for them; the sentences are Java's.
func TestClosureLimits(t *testing.T) {
	t.Run("a parent chain deeper than 32 is incomplete", func(t *testing.T) {
		m := newMemory(t)
		for i := 0; i < 40; i++ {
			name := "p" + strings.Repeat("x", i)
			m.host(name + ":1")
			m.pom(name+":1", parent("p"+strings.Repeat("x", i+1), "1"))
		}
		m.host("p" + strings.Repeat("x", 40) + ":1")
		m.pom("p"+strings.Repeat("x", 40)+":1", "")
		contains(t, m.incomplete("p:1").Reason, "its parent chain is deeper than 32")
	})
	t.Run("a property that does not settle in 16 rounds is unresolved", func(t *testing.T) {
		if got := resolve("${a}", map[string]string{"a": "${b}", "b": "${a}"}); got != "" {
			t.Errorf("a cycle resolved to %q", got)
		}
		// Each round replaces once; the 16th round only looks. So 15
		// replacements settle and 16 do not.
		chain := map[string]string{}
		for i := 0; i < 14; i++ {
			chain["p"+string(rune('a'+i))] = "${p" + string(rune('a'+i+1)) + "}"
		}
		chain["po"] = " 1.0 "
		if got := resolve("${pa}", chain); got != "1.0" {
			t.Errorf("15 replacements: %q", got)
		}
		chain["po"] = "${pp}"
		chain["pp"] = "1.0"
		if got := resolve("${pa}", chain); got != "" {
			t.Errorf("16 replacements resolved to %q", got)
		}
		if got := resolve("${open", nil); got != "" {
			t.Errorf("an unclosed ${ resolved to %q", got)
		}
	})
	t.Run("the walk stops after 20000 coordinates", func(t *testing.T) {
		m := newMemory(t)
		var seeds []string
		empty := []byte("<project/>")
		for i := 0; i <= MaxCoordinatesRead; i++ {
			coordinate := "a" + strings.Repeat("0", 5-len(itoa(i))) + itoa(i) + ":1"
			m.hosted[c(coordinate)] = struct{}{}
			m.poms[c(coordinate)] = empty
			seeds = append(seeds, coordinate)
		}
		incomplete := m.incomplete(seeds...)
		if incomplete.Reason != "the walk passed 20000 coordinates" || incomplete.Coordinate != c("a20000:1") {
			t.Errorf("%+v", incomplete)
		}
	})
	t.Run("built-ins: a parent property and the parent's version beneath", func(t *testing.T) {
		m := newMemory(t)
		m.host("app:1.0.0", "lib:1.0.0", "lib:7")
		// No own version: the parent's. ${project.parent.version} is the
		// parent's too. The parent's artifact is not stored, so nothing is
		// inherited and that is no gap.
		m.poms[c("app:1.0.0")] = []byte("<project><artifactId>app</artifactId>" +
			"<parent><groupId>" + g + "</groupId><artifactId>elsewhere</artifactId><version>7</version></parent>" +
			"<dependencies><dependency><groupId>${project.groupId}</groupId><artifactId>lib</artifactId><version>${project.parent.version}</version></dependency></dependencies></project>")
		m.pom("lib:7", "")
		if got := keys(m.closed("app:1.0.0")); !slices.Equal(got, []string{c("lib:7")}) {
			t.Errorf("reached %v", got)
		}
	})
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var digits []byte
	for ; i > 0; i /= 10 {
		digits = append([]byte{byte('0' + i%10)}, digits...)
	}
	return string(digits)
}

// The pom reader against the Java DOM parser: what is a pom, what is a dead
// end (nil, ""), and what this reader cannot say (nil, reason).
func TestParsePom(t *testing.T) {
	const body = "<groupId>g</groupId><artifactId>a</artifactId><version>1</version>"
	cases := []struct {
		name, input string
		want        string // "pom", "dead end" or "unsure"
	}{
		{"a plain pom", "<project>" + body + "</project>", "pom"},
		{"with declaration and namespace", `<?xml version="1.0" encoding="UTF-8"?>` + "\n" + `<project xmlns="http://maven.apache.org/POM/4.0.0">` + body + "</project>\n", "pom"},
		{"an empty project, padded", "<project/>\n\n\n\n", "pom"},
		{"a byte order mark", "\xEF\xBB\xBF<project/>", "pom"},
		{"latin 1, declared", `<?xml version="1.0" encoding="ISO-8859-1"?><project><name>M` + "\xFC" + `ller</name></project>`, "pom"},
		{"comments and instructions around the root", "<!-- a --><?pi x?><project/><!-- b -->", "pom"},
		{"the byte x", "x", "dead end"},
		{"empty", "", "dead end"},
		{"only white space", " \n", "dead end"},
		{"JSON", `{"project":1}`, "dead end"},
		{"another root", "<settings/>", "dead end"},
		{"a prefixed root is not project to a reader without namespaces", `<m:project xmlns:m="http://maven.apache.org/POM/4.0.0"/>`, "dead end"},
		{"a DOCTYPE is refused", `<!DOCTYPE project [<!ENTITY x "y">]><project/>`, "dead end"},
		{"cut short", "<project><groupId>g</groupId>", "dead end"},
		{"an end tag of another element", "<project><a></b></project>", "dead end"},
		{"text after the root", "<project/>x", "dead end"},
		{"two roots", "<project/><project/>", "dead end"},
		{"an entity nothing declares", "<project><name>&nbsp;</name></project>", "dead end"},
		{"an attribute twice", `<project a="1" a="2"/>`, "dead end"},
		{"the declaration after white space", ` <?xml version="1.0"?><project/>`, "dead end"},
		{"an HTML page", "<html><body><br></body></html>", "dead end"},
		{"UTF-16", "\xFF\xFE<\x00p\x00", "unsure"},
		{"an encoding this reader does not have", `<?xml version="1.0" encoding="Shift_JIS"?><project/>`, "unsure"},
		{"XML 1.1", `<?xml version="1.1"?><project/>`, "unsure"},
		{"bytes that are not UTF-8", "<project><name>M\xFCller</name></project>", "unsure"},
		{"a name with two colons", "<project><a:b:c/></project>", "unsure"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, unsure := parsePom([]byte(tc.input))
			got := "dead end"
			if p != nil {
				got = "pom"
			} else if unsure != "" {
				got = "unsure"
			}
			if got != tc.want {
				t.Errorf("got %s (%q), want %s", got, unsure, tc.want)
			}
		})
	}

	t.Run("what is read", func(t *testing.T) {
		p, _ := parsePom([]byte(`<project>
			<parent><groupId> pg </groupId><artifactId>pa</artifactId><version>pv</version><relativePath>../x</relativePath></parent>
			<artifactId>a</artifactId>
			<properties><one> 1 </one><one>2</one><empty> </empty><cdata><![CDATA[c]]>d</cdata><amp>a&amp;b</amp></properties>
			<properties><late>x</late></properties>
			<dependencyManagement>
				<dependencies><dependency><groupId>g</groupId><artifactId>bom</artifactId><version>1</version><scope>import</scope><type>pom</type></dependency></dependencies>
				<dependencies><dependency><groupId>g</groupId><artifactId>m</artifactId></dependency></dependencies>
			</dependencyManagement>
			<dependencyManagement><dependencies><dependency><artifactId>second-block</artifactId></dependency></dependencies></dependencyManagement>
			<dependencies>
				<dependency><groupId>g</groupId><artifactId>d1</artifactId><version>1</version><optional>true</optional>
					<exclusions><exclusion><groupId>x</groupId><artifactId>y</artifactId></exclusion></exclusions></dependency>
				<dependency><groupId>g</groupId><artifactId>t</artifactId><scope> test </scope></dependency>
			</dependencies>
			<dependencies><dependency><artifactId>d2</artifactId><artifactId>ignored</artifactId></dependency></dependencies>
			<build><plugins><plugin><dependencies><dependency><artifactId>plugin-dep</artifactId></dependency></dependencies></plugin></plugins></build>
			<profiles><profile><dependencies><dependency><artifactId>profile-dep</artifactId></dependency></dependencies></profile></profiles>
		</project>`))
		if p == nil {
			t.Fatal("not parsed")
		}
		if p.groupID != "pg" || p.artifactID != "a" || p.version != "pv" || *p.parent != (rawRef{"pg", "pa", "pv", ""}) {
			t.Errorf("coordinates %+v parent %+v", p, p.parent)
		}
		if !maps.Equal(p.properties, map[string]string{"one": "1", "cdata": "cd", "amp": "a&b"}) {
			t.Errorf("properties %v", p.properties)
		}
		if !slices.Equal(p.managed, []rawRef{{"g", "bom", "1", "import"}, {"g", "m", "", ""}}) {
			t.Errorf("managed %v", p.managed)
		}
		if !slices.Equal(p.dependencies, []rawRef{{"g", "d1", "1", ""}, {"", "d2", "", ""}}) {
			t.Errorf("dependencies %v", p.dependencies)
		}
	})
}

func TestLoadProperties(t *testing.T) {
	got, err := loadProperties([]byte("# a comment\n! another\n\n" +
		"deployment-artifact=eu.wohlben.qits\\:ext-deployment\\:1.0\r\n" +
		"  spaced : value with spaces  \n" +
		"continued = one \\\n    two\n" +
		"tab\\tkey value\n" +
		"unicode=\\u00e4\xE4\n" +
		"empty\n" +
		"twice=1\ntwice=2\n" +
		"last=no newline\\"))
	want := map[string]string{
		"deployment-artifact": "eu.wohlben.qits:ext-deployment:1.0",
		"spaced":              "value with spaces  ",
		"continued":           "one two",
		"tab\tkey":            "value",
		"unicode":             "ää",
		"empty":               "",
		"twice":               "2",
		"last":                "no newline",
	}
	if err != nil || !maps.Equal(got, want) {
		t.Errorf("got %q, %v", got, err)
	}
	if _, err := loadProperties([]byte("a=\\u12")); err == nil || err.Error() != `java.lang.IllegalArgumentException: Malformed \uxxxx encoding.` {
		t.Errorf("a bad escape: %v", err)
	}
}

func TestSbomComponents(t *testing.T) {
	for _, bad := range []string{"", "[]", "null", `"text"`, "{", `{} x`} {
		if _, err := sbomComponents([]byte(bad)); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
	if _, err := sbomComponents([]byte("[]")); err == nil || err.Error() != "java.lang.IllegalArgumentException: not a JSON object" {
		t.Errorf("an array: %v", err)
	}
	named, err := sbomComponents([]byte(`{"metadata":{"component":{"purl":"pkg:maven/g/self@1"}},"dependencies":[{"ref":"pkg:maven/g/dep@1"}],
		"components":[
			{"purl":" pkg:maven/g/a@1 "},
			{"PURL":"pkg:maven/g/upper@1","group":"g","name":"exact-keys","version":"1"},
			{"purl":"pkg:maven/g/a@1"},
			{"purl":7,"group":"g","name":"number-purl","version":"1"},
			{"purl":"pkg:maven/no-version","group":"g","name":"not-used","version":"1"},
			{"group":"g","name":"blank-version","version":" "},
			"text", null,
			{"purl":"pkg:maven/g%2Eh/n%20x@1%2E0?a=b@c"}
		]}`))
	if want := []string{"g:a:1", "g:exact-keys:1", "g:number-purl:1", "g.h:n x:1.0"}; err != nil || !slices.Equal(named, want) {
		t.Errorf("named %q, %v", named, err)
	}
}
