package contracts_test

import (
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/contracts"
	"qits.wohlben.eu/qits-integrations-golib/entitydocs"
	"qits.wohlben.eu/qits-integrations-golib/pgtest"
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
		// The families' tables, as they stood when this map was written. The
		// owner of each family corrects its own lines.
		"blobs_record":          entitydocs.Domain("listArtifactRecords", "uploadBlob"),
		"contenthash_entry":     entitydocs.Domain("getContentHash", "getNewestContentHash"),
		"maven_content_hash":    entitydocs.Domain("getContentHash", "getNewestContentHash"),
		"daemons_binary":        entitydocs.Domain("listDaemons", "listDaemonVersions"),
		"docs_site":             entitydocs.Domain("listDocsSites", "listDocsVersions", "getDocsVersion", "listDocsSiteSummaries", "listDocsVersionSummaries"),
		"docs_file":             entitydocs.Domain("getDocsVersion"),
		"gomod_version":         entitydocs.Domain("listGoModuleVersions"),
		"gomod_file":            entitydocs.Technical("The files of a Go module version; the go command reads them by path"),
		"maven_file":            entitydocs.Domain("listMavenPackages", "listMavenVersionSummaries"),
		"npm_version":           entitydocs.Domain("getNpmPackument", "listNpmPackages", "listNpmVersionSummaries"),
		"npm_dist_tag":          entitydocs.Domain("getNpmPackument"),
		"npm_version_tombstone": entitydocs.Technical("Versions that were removed, so that a version is never published twice"),
		"oci_manifest":          entitydocs.Domain("listImages", "listImageManifestSummaries"),
		"oci_manifest_ref":      entitydocs.Technical("Which blobs a manifest names; the GC reads it"),
		"oci_tag":               entitydocs.Domain("listImageTags", "listImageTagSummaries"),
		"sbom_document":         entitydocs.Domain("listSbomVersions"),
	},
}

// TestEntityDiagram keeps docs/database/artifacts.md current.
func TestEntityDiagram(t *testing.T) {
	o := entityDocs
	o.DSN = pgtest.DSN(t)
	entitydocs.CheckDiagrams(t, o)
}

// TestEntityExposure keeps docs/entities.json current and every table marked.
func TestEntityExposure(t *testing.T) {
	o := entityDocs
	o.DSN = pgtest.DSN(t)
	entitydocs.CheckExposure(t, o)
}
