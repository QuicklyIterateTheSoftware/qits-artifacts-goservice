package contracts_test

import (
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
	"qits.wohlben.eu/qits-integrations-golib/contracts"
	"qits.wohlben.eu/qits-integrations-golib/entitydocs"
)

// entityDocs are this service's entity docs: the ER diagram of its database
// (docs/database/artifacts.md) and the entity exposure map
// (docs/entities.json), written from the migrations and the sqlc models.
// .config/qits/release.yml declares both, so the release publishes them in
// @contracts/<application>, where the landing app reads them.
//
// EVERY TABLE NEEDS A MARKING HERE. A family that adds a table adds its line
// to Tables (this map is the one place in this package a family edits; see
// AGENTS.md, "Contract states"), then writes both files again:
//
//	QITS_GOLDEN_UPDATE=true go test ./internal/contracts/ -run 'TestEntity' -count=1
//
// Markings: entitydocs.Domain(<operationIds that hand the rows out>),
// entitydocs.Technical(<why no API hands it out>). The Java service's map
// (its docs/entities.json) names the operations of the tables it had.
var entityDocs = entitydocs.Options{
	Units:   []entitydocs.Unit{{Name: "artifacts", Schema: "migrations"}},
	OpenAPI: contracts.OpenAPIFile,
	Tables: map[string]entitydocs.Marking{
		// base
		"repository": entitydocs.Domain("listRepositories"),
		"stored_file": entitydocs.Technical("One row per file on the volume: its size, digests and times. " +
			"Each family hands its files out through its own tables and routes"),
		// releaseorigin
		"release_origin": entitydocs.Domain("listReleaseOrigins"),
		"releaseorigin_rename": entitydocs.Technical("The name each renamed repository has now, from the rename events. " +
			"The reads of release origins and docs versions show it in place of the recorded name"),
		// The families' tables, checked against the migrations and the routes
		// when the families were joined. The owner of each family keeps its
		// own lines current.
		"blobs_record":          entitydocs.Domain("listArtifactRecords", "uploadBlob"),
		"contenthash_entry":     entitydocs.Domain("getContentHash", "getNewestContentHash"),
		"daemons_binary":        entitydocs.Domain("listDaemons", "listDaemonVersions"),
		"docs_site":             entitydocs.Domain("listDocsSites", "listDocsVersions", "getDocsVersion", "listDocsSiteSummaries", "listDocsVersionSummaries"),
		"docs_file":             entitydocs.Domain("getDocsVersion"),
		"gomod_version":         entitydocs.Technical("The lock of one Go module version while its files are written. A row does not mean the version is published"),
		"gomod_file":            entitydocs.Domain("listGoModuleVersions"),
		"maven_file":            entitydocs.Domain("getMavenMetadata", "listMavenPackages", "listMavenVersionSummaries"),
		"npm_version":           entitydocs.Domain("getNpmPackument", "listNpmPackages", "listNpmVersionSummaries"),
		"npm_dist_tag":          entitydocs.Domain("getNpmPackument"),
		"npm_version_tombstone": entitydocs.Technical("Versions the GC or a purge deleted. Such a version may be published again only with the same tarball bytes"),
		"oci_manifest":          entitydocs.Domain("listImages", "listImageManifestSummaries"),
		"oci_manifest_ref":      entitydocs.Technical("Which blobs a manifest names; the GC reads it"),
		"oci_tag":               entitydocs.Domain("listImageTags", "listImageTagSummaries"),
		"sbom_document":         entitydocs.Domain("listSbomVersions"),
		"apk_file":              entitydocs.Domain("listApks", "listApkVersions"),
		// mirror
		"oci_mirror_upstream": entitydocs.Domain("listMirrorUpstreams", "listMirrorRepositories"),
		"oci_mirror_tag_check": entitydocs.Technical(
			"Freshness timestamp of the last upstream HEAD check for a cached OCI mirror tag"),
		"npm_proxy_packument": entitydocs.Technical(
			"Cached verbatim upstream npm packument JSON with ETag and fetch timestamp"),
		"maven_proxy_metadata": entitydocs.Technical(
			"Cached upstream maven-metadata.xml document with ETag, Last-Modified and fetch timestamp"),
		"go_proxy_document": entitydocs.Technical(
			"Cached upstream Go module proxy metadata documents (@v/list, @latest) with validators and fetch timestamp"),
		"pypi_index": entitydocs.Technical(
			"Cached PyPI project page (gzip of the JSON as served) with ETag and fetch timestamp"),
		"pypi_file": entitydocs.Technical(
			"Files named by the cached PyPI project pages, with the digests they must have; only these are fetched and served"),
		"hf_commit": entitydocs.Technical(
			"Commit of a cached Hugging Face model with its last access; refs, documents and files go with it"),
		"hf_ref": entitydocs.Technical(
			"Commit that a branch or tag of a Hugging Face model pointed at, with the fetch timestamp"),
		"hf_document": entitydocs.Technical(
			"Cached Hugging Face API answer about a commit (gzip of the JSON as served): the model's info or a page of its file list"),
		"hf_file": entitydocs.Technical(
			"File of a Hugging Face commit with its size and its blob on the volume, named by the digest it must have"),
	},
}

// TestEntityDiagram keeps docs/database/artifacts.md current.
func TestEntityDiagram(t *testing.T) {
	o := entityDocs
	o.DSN = testkit.DSN(t)
	entitydocs.CheckDiagrams(t, o)
}

// TestEntityExposure keeps docs/entities.json current and every table marked.
func TestEntityExposure(t *testing.T) {
	o := entityDocs
	o.DSN = testkit.DSN(t)
	entitydocs.CheckExposure(t, o)
}
