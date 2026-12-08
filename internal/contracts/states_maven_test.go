package contracts_test

import (
	"strings"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/contracts/states"
)

// The Maven states and the Maven content-hash state. All of them seed
// through PUT /artifacts/maven/maven/....

const (
	stMavenGroup    = "eu.wohlben.qits"
	stMavenArtifact = "contract-maven"
	stMavenVersion  = "2100.1.0"
	// The coordinate that nothing deploys, except the recorded publish.
	stMavenAbsentArtifact = "contract-absent"

	// The two versions of the package page state. Only the newer has an SBOM.
	stMavenPageOlderVersion = "2100.1.0"
	stMavenPageNewerVersion = "2100.2.0"

	// The coordinate of the content-hash state, and its hash.
	stHashType     = "maven"
	stHashGroup    = "eu.wohlben.qits"
	stHashArtifact = "contract-artifact"
	stHashName     = stHashGroup + ":" + stHashArtifact
	stHashVersion  = "2100.1.0"

	stContentHashHeader = "X-Artifacts-Content-Hash"

	// fxMavenJarBytes is the body of a jar deploy at 2100.1.0: a stand-in,
	// because the repository stores the bytes of a file and does not read them.
	fxMavenJarBytes = "contract jar 2100.1.0\n"
)

// stContentHash is the content hash of both content-hash states.
var stContentHash = "v1:sha256:" + strings.Repeat("c", 64)

// fxMavenJar is the stand-in jar of a version.
func fxMavenJar(version string) string {
	return "contract jar " + version + "\n"
}

// fxMavenPom is the pom that a deploy of the artifact at the version sends.
func fxMavenPom(artifactID, version string) string {
	return fxPom(stMavenGroup, artifactID, version)
}

func fxPom(group, artifactID, version string) string {
	return "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<project>\n" +
		"  <modelVersion>4.0.0</modelVersion>\n" +
		"  <groupId>" + group + "</groupId>\n" +
		"  <artifactId>" + artifactID + "</artifactId>\n" +
		"  <version>" + version + "</version>\n" +
		"</project>\n"
}

// stMavenFilePath is the path of one file of a version in the maven repository.
func stMavenFilePath(artifactID, version, extension string) string {
	return "/artifacts/maven/" + stRepoMaven + "/" +
		strings.ReplaceAll(stMavenGroup, ".", "/") + "/" + artifactID + "/" + version + "/" +
		artifactID + "-" + version + extension
}

func init() {
	stRegister("a maven artifact published at a version", func() map[string]string { return stMavenParams(stMavenArtifact) }, stContractMavenPom)
	stRegister("no maven artifact published at the version", func() map[string]string { return stMavenParams(stMavenAbsentArtifact) }, nil)
	stRegister("a maven jar published at a version", func() map[string]string { return stMavenParams(stMavenArtifact) }, func(c *states.Context) error {
		// As a release deploys it: the jar, then the pom.
		if err := stDeployMavenJar(c, stMavenArtifact, stMavenVersion); err != nil {
			return err
		}
		return stContractMavenPom(c)
	})
	stRegister("no maven jar published at the version", func() map[string]string { return stMavenParams(stMavenAbsentArtifact) }, nil)

	stRegister("a content hash recorded for the coordinate", func() map[string]string {
		return map[string]string{"name": stHashName, "type": stHashType, "version": stHashVersion}
	}, func(c *states.Context) error {
		// The pom is the "published" mark of the version, so it alone is enough.
		return stExpect(c, states.Request{
			Method:      "PUT",
			Path:        stMavenFilePath(stHashArtifact, stHashVersion, ".pom"),
			ContentType: "application/xml",
			Header:      map[string]string{stContentHashHeader: stContentHash},
			Body:        []byte(fxPom(stHashGroup, stHashArtifact, stHashVersion)),
		}, 201)
	})

	stRegister("a maven coordinate with an sbom on one of two versions", func() map[string]string {
		coordinate := stMavenGroup + ":" + stMavenArtifact
		return map[string]string{
			"mavenPackage":    coordinate,
			"mavenRepository": stRepoMaven,
			"packageName":     coordinate,
			"packageType":     stSbomType,
			"version":         stMavenPageNewerVersion,
		}
	}, func(c *states.Context) error {
		for _, version := range []string{stMavenPageOlderVersion, stMavenPageNewerVersion} {
			if err := stDeployMavenJar(c, stMavenArtifact, version); err != nil {
				return err
			}
			if err := stDeployMavenPom(c, stMavenArtifact, version); err != nil {
				return err
			}
		}
		return stPublishSbom(c, stSbomType, stMavenGroup+":"+stMavenArtifact, stMavenPageNewerVersion, fxMavenPageSbomDocument)
	})
}

func stMavenParams(artifactID string) map[string]string {
	return map[string]string{
		"artifact":  artifactID,
		"groupPath": strings.ReplaceAll(stMavenGroup, ".", "/"),
		"name":      stMavenGroup + ":" + artifactID,
		"type":      "maven",
		"version":   stMavenVersion,
	}
}

func stDeployMavenPom(c *states.Context, artifactID, version string) error {
	return stExpect(c, states.Request{
		Method:      "PUT",
		Path:        stMavenFilePath(artifactID, version, ".pom"),
		ContentType: "application/xml",
		Body:        []byte(fxMavenPom(artifactID, version)),
	}, 201)
}

func stDeployMavenJar(c *states.Context, artifactID, version string) error {
	return stExpect(c, states.Request{
		Method:      "PUT",
		Path:        stMavenFilePath(artifactID, version, ".jar"),
		ContentType: "application/java-archive",
		Body:        []byte(fxMavenJar(version)),
	}, 201)
}

// stContractMavenPom deploys the pom of contract-maven 2100.1.0.
func stContractMavenPom(c *states.Context) error {
	return stDeployMavenPom(c, stMavenArtifact, stMavenVersion)
}
