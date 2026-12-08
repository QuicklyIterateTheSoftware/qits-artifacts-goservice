package contracts_test

import (
	"crypto/sha1"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"strconv"
	"strings"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/contracts/states"
)

// The npm states. All of them seed through the npm registry API under
// /artifacts/npm/npm, with the document that `npm publish` sends.

const (
	// Not scoped, so its path is one segment.
	stNpmPackage       = "contract-package"
	stNpmAbsentPackage = "contract-absent-package"
	stNpmVersion       = "2100.1.0"
	stNpmTag           = "main"

	// A scoped package: its name has the "@" and the "/" of a scope.
	stNpmScopedPackage = "@contract/contract-scoped"
	stNpmSbomType      = "npm"

	// The two versions of the scoped package. Both dist-tags end on the
	// newer one, and only the newer has an SBOM.
	stNpmPageOlderVersion = "2100.1.0"
	stNpmPageNewerVersion = "2100.2.0"
)

// fxNpmManifest is the package.json of a version, without a newline.
func fxNpmManifest(name, version string) string {
	return "{\"name\":\"" + name + "\",\"version\":\"" + version +
		"\",\"description\":\"a contract package\",\"license\":\"MIT\"}"
}

// fxNpmTarball is the tarball of a version: package/package.json only.
func fxNpmTarball(name, version string) []byte {
	return fxTarGz(map[string]string{"package/package.json": fxNpmManifest(name, version) + "\n"})
}

// fxNpmPublishDocument is the document that `npm publish` PUTs for the
// version: the manifest with its dist, the dist-tag latest, and the tarball
// as an attachment under the full (scoped) name.
func fxNpmPublishDocument(name, at string) string {
	tarball := fxNpmTarball(name, at)
	manifest := fxNpmManifest(name, at)
	shasum := sha1.Sum(tarball)
	integrity := sha512.Sum512(tarball)
	version := manifest[:len(manifest)-1] +
		",\"_id\":\"" + name + "@" + at + "\",\"dist\":{\"shasum\":\"" +
		hex.EncodeToString(shasum[:]) + "\",\"integrity\":\"sha512-" +
		base64.StdEncoding.EncodeToString(integrity[:]) + "\"}}"
	return "{\"_id\":\"" + name + "\",\"name\":\"" + name + "\"," +
		"\"dist-tags\":{\"latest\":\"" + at + "\"}," +
		"\"versions\":{\"" + at + "\":" + version + "}," +
		"\"access\":\"public\"," +
		"\"_attachments\":{\"" + name + "-" + at + ".tgz\":{" +
		"\"content_type\":\"application/octet-stream\",\"data\":\"" +
		base64.StdEncoding.EncodeToString(tarball) + "\",\"length\":" +
		strconv.Itoa(len(tarball)) + "}}}"
}

func init() {
	stRegister("an npm package published at a version", func() map[string]string { return stNpmParams(stNpmPackage) }, stContractNpmPackage)
	stRegister("no npm package with the given name", func() map[string]string { return stNpmParams(stNpmAbsentPackage) }, nil)

	stRegister("a content hash recorded for an npm package", func() map[string]string {
		return map[string]string{"name": stNpmPackage, "type": "npm", "version": stNpmVersion}
	}, func(c *states.Context) error {
		return stExpect(c, states.Request{
			Method:      "PUT",
			Path:        "/artifacts/npm/" + stRepoNpm + "/" + stNpmPackage,
			ContentType: "application/json",
			Header:      map[string]string{stContentHashHeader: stContentHash},
			Body:        []byte(fxNpmPublishDocument(stNpmPackage, stNpmVersion)),
		}, 201)
	})

	stRegister("a scoped npm package with an sbom on one of two versions", func() map[string]string {
		return map[string]string{
			"npmPackage":    stNpmScopedPackage,
			"npmRepository": stRepoNpm,
			"packageName":   stNpmScopedPackage,
			"packageType":   stNpmSbomType,
			"version":       stNpmPageNewerVersion,
		}
	}, func(c *states.Context) error {
		// The npm CLI writes the scoped name with "%2f"; the SBOM publish
		// writes it as it is.
		escaped := strings.ReplaceAll(stNpmScopedPackage, "/", "%2f")
		for _, version := range []string{stNpmPageOlderVersion, stNpmPageNewerVersion} {
			if err := stExpect(c, states.Request{
				Method:      "PUT",
				Path:        "/artifacts/npm/" + stRepoNpm + "/" + escaped,
				ContentType: "application/json",
				Body:        []byte(fxNpmPublishDocument(stNpmScopedPackage, version)),
			}, 201); err != nil {
				return err
			}
		}
		if err := stExpect(c, states.Request{
			Method:      "PUT",
			Path:        "/artifacts/npm/" + stRepoNpm + "/-/package/" + escaped + "/dist-tags/" + stNpmTag,
			ContentType: "application/json",
			Body:        []byte("\"" + stNpmPageNewerVersion + "\""),
		}, 200); err != nil {
			return err
		}
		return stPublishSbom(c, stNpmSbomType, stNpmScopedPackage, stNpmPageNewerVersion, fxNpmPageSbomDocument)
	})
}

// stNpmParams: "name" repeats "package", because some consumers read every
// ecosystem by name.
func stNpmParams(name string) map[string]string {
	return map[string]string{
		"name":    name,
		"package": name,
		"tag":     stNpmTag,
		"tarball": name + "-" + stNpmVersion + ".tgz",
		"version": stNpmVersion,
	}
}

// stContractNpmPackage publishes contract-package 2100.1.0 with latest on it.
func stContractNpmPackage(c *states.Context) error {
	return stExpect(c, states.Request{
		Method:      "PUT",
		Path:        "/artifacts/npm/" + stRepoNpm + "/" + stNpmPackage,
		ContentType: "application/json",
		Body:        []byte(fxNpmPublishDocument(stNpmPackage, stNpmVersion)),
	}, 201)
}
