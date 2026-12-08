package contracts_test

import (
	"strings"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/contracts/states"
)

// The SBOM states. All of them seed through PUT /artifacts/sboms/....

const (
	stSbomType    = "maven"
	stSbomName    = "eu.wohlben.qits:contract-artifact"
	stSbomVersion = "2100.1.0"

	// The media type of an SBOM publish.
	fxCycloneDXJSON = "application/vnd.cyclonedx+json"

	// The Go module SBOM: the declared name without the module prefix, and
	// the calver of the release (its Go version is v0.21000101.10101).
	stGoSbomType    = "go"
	stGoSbomName    = "contract-module"
	stGoSbomVersion = "2100.101.10101"
)

// fxSbomDocument is the CycloneDX document that the SBOM states store and
// the recorded publish sends: one root, two components with purls, and the
// dependency graph.
const fxSbomDocument = "{\"bomFormat\":\"CycloneDX\",\"specVersion\":\"1.6\",\"version\":1," +
	"\"metadata\":{\"component\":{\"bom-ref\":\"pkg:maven/eu.wohlben.qits/contract-artifact@2100.1.0\"," +
	"\"type\":\"library\",\"name\":\"contract-artifact\",\"version\":\"2100.1.0\"," +
	"\"purl\":\"pkg:maven/eu.wohlben.qits/contract-artifact@2100.1.0\"}}," +
	"\"components\":[" +
	"{\"bom-ref\":\"pkg:maven/eu.wohlben.qits/contract-library@1.0.0\",\"type\":\"library\"," +
	"\"name\":\"contract-library\",\"version\":\"1.0.0\"," +
	"\"purl\":\"pkg:maven/eu.wohlben.qits/contract-library@1.0.0\"}," +
	"{\"bom-ref\":\"pkg:npm/contract-helper@2.0.0\",\"type\":\"library\"," +
	"\"name\":\"contract-helper\",\"version\":\"2.0.0\"," +
	"\"purl\":\"pkg:npm/contract-helper@2.0.0\"}]," +
	"\"dependencies\":[" +
	"{\"ref\":\"pkg:maven/eu.wohlben.qits/contract-artifact@2100.1.0\"," +
	"\"dependsOn\":[\"pkg:maven/eu.wohlben.qits/contract-library@1.0.0\"]}," +
	"{\"ref\":\"pkg:maven/eu.wohlben.qits/contract-library@1.0.0\"," +
	"\"dependsOn\":[\"pkg:npm/contract-helper@2.0.0\"]}," +
	"{\"ref\":\"pkg:npm/contract-helper@2.0.0\",\"dependsOn\":[]}]}"

// fxMavenPageSbomDocument is fxSbomDocument with contract-maven at 2100.2.0
// as its root.
var fxMavenPageSbomDocument = strings.ReplaceAll(strings.ReplaceAll(fxSbomDocument,
	"eu.wohlben.qits/contract-artifact@2100.1.0",
	"eu.wohlben.qits/"+stMavenArtifact+"@"+stMavenPageNewerVersion),
	"\"name\":\"contract-artifact\",\"version\":\"2100.1.0\"",
	"\"name\":\""+stMavenArtifact+"\",\"version\":\""+stMavenPageNewerVersion+"\"")

// fxNpmPageSbomDocument is fxSbomDocument with the scoped npm package at
// 2100.2.0 as its root.
var fxNpmPageSbomDocument = strings.ReplaceAll(strings.ReplaceAll(fxSbomDocument,
	"pkg:maven/eu.wohlben.qits/contract-artifact@2100.1.0",
	"pkg:npm/%40contract/contract-scoped@"+stNpmPageNewerVersion),
	"\"name\":\"contract-artifact\",\"version\":\"2100.1.0\"",
	"\"name\":\""+stNpmScopedPackage+"\",\"version\":\""+stNpmPageNewerVersion+"\"")

// The purls of the Go module SBOM: the module path at its Go version.
const (
	fxGoSbomRoot       = "pkg:golang/qits.wohlben.eu/" + stGoSbomName + "@v0.21000101.10101?type=module"
	fxGoSbomLibrary    = "pkg:golang/qits.wohlben.eu/contract-golib@v0.21000101.10000?type=module"
	fxGoSbomThirdParty = "pkg:golang/github.com/google/uuid@v1.6.0?type=module"
)

// fxGoSbomDocument is a CycloneDX 1.6 document as cyclonedx-gomod writes
// it: the module as the root, one internal and one third-party module, and
// the dependency graph.
const fxGoSbomDocument = "{\"bomFormat\":\"CycloneDX\",\"specVersion\":\"1.6\",\"version\":1," +
	"\"metadata\":{\"component\":{\"bom-ref\":\"" + fxGoSbomRoot + "\"," +
	"\"type\":\"application\",\"name\":\"qits.wohlben.eu/" + stGoSbomName + "\"," +
	"\"version\":\"v0.21000101.10101\",\"purl\":\"" + fxGoSbomRoot + "\"}}," +
	"\"components\":[" +
	"{\"bom-ref\":\"" + fxGoSbomLibrary + "\",\"type\":\"library\"," +
	"\"name\":\"qits.wohlben.eu/contract-golib\",\"version\":\"v0.21000101.10000\"," +
	"\"scope\":\"required\",\"purl\":\"" + fxGoSbomLibrary + "\"}," +
	"{\"bom-ref\":\"" + fxGoSbomThirdParty + "\",\"type\":\"library\"," +
	"\"name\":\"github.com/google/uuid\",\"version\":\"v1.6.0\"," +
	"\"scope\":\"required\",\"purl\":\"" + fxGoSbomThirdParty + "\"}]," +
	"\"dependencies\":[" +
	"{\"ref\":\"" + fxGoSbomRoot + "\",\"dependsOn\":[\"" + fxGoSbomLibrary + "\"]}," +
	"{\"ref\":\"" + fxGoSbomLibrary + "\",\"dependsOn\":[\"" + fxGoSbomThirdParty +
	"\"]}," +
	"{\"ref\":\"" + fxGoSbomThirdParty + "\",\"dependsOn\":[]}]}"

func init() {
	stRegister("no sbom published for the coordinate", stSbomParams, nil)
	stRegister("an sbom published for the coordinate", stSbomParams, stContractSbom)
	stRegister("a go module with an sbom", func() map[string]string {
		return map[string]string{"packageName": stGoSbomName, "packageType": stGoSbomType, "version": stGoSbomVersion}
	}, func(c *states.Context) error {
		return stPublishSbom(c, stGoSbomType, stGoSbomName, stGoSbomVersion, fxGoSbomDocument)
	})
}

func stSbomParams() map[string]string {
	return map[string]string{
		"coordinate":  stSbomType + "/" + stSbomName,
		"packageName": stSbomName,
		"packageType": stSbomType,
		"version":     stSbomVersion,
	}
}

// stPublishSbom publishes a document for the package at the version. The
// package name goes into the path as it is: ":", "@" and "/" stay literal.
func stPublishSbom(c *states.Context, packageType, name, version, document string) error {
	return stExpect(c, states.Request{
		Method:      "PUT",
		Path:        "/artifacts/sboms/" + packageType + "/" + name + "/-/" + version,
		ContentType: fxCycloneDXJSON,
		Body:        []byte(document),
	}, 201)
}

// stContractSbom publishes fxSbomDocument for the contract artifact.
func stContractSbom(c *states.Context) error {
	return stPublishSbom(c, stSbomType, stSbomName, stSbomVersion, fxSbomDocument)
}
