package contracts_test

import (
	"encoding/hex"
	"fmt"
	"strings"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/contracts/states"
)

// The docs states: the sites, their bundles, and the set-ups.
//
// Every bundle is published through PUT /artifacts/docs/docs/{site}/-/{version}
// with its metadata as X-Artifacts-Meta-<key> headers. The site name goes
// into the path as it is: "@" and "/" stay literal.
//
// The Java class also stamps fixed publish times by SQL for the catalog,
// markdown and API-docs states. The API cannot do that: these are gaps.

const (
	stDocsSite           = "contract-docs-site"
	stDocsVersion        = "2100.1.0"
	stDocsFeatureVersion = "2100.2.0"
	stDocsPath           = "index.html"
	stDocsBranch         = "main"
	stDocsFeatureBranch  = "feature/contract"

	// The metadata keys of a docs publish.
	stBranchKey          = "git.branch.name"
	stRepositoryKey      = "git.repository.name"
	stCommitKey          = "git.commit.hash"
	stContentHashKey     = "content.hash"
	stReleaseRequestKey  = "release.request.qualified-id"
	stMetaHeaderPrefix   = "X-Artifacts-Meta-"
	stDocsBundleType     = "application/gzip"
	stChangelogFile      = "CHANGELOG.md"
	stGoldenIndexPath    = "golden-masters/index.json"
	stContractsEntities  = "entities.json"
	stChangelogRepo      = "contract-repository"
	stChangelogVersion   = "2100.1.0"
	stChangelogSite      = "@changelog/" + stChangelogRepo
	stNamingRoutesSite   = "@routes/contract-frontend"
	stNamingContractSite = "@contracts/contract-service"
	stNamingRoutesRepo   = "contract-frontend"
	stNamingContractRepo = "contract-service"
)

// The content hash of the content-hash state: fixed, in the shape the CLI
// computes. It is not the digest of the bundle.
var stDocsContentHash = "sha256:" + strings.Repeat("d", 64)

// fxDocsBundle is the bundle of the plain docs states: one index.html.
var fxDocsBundle = fxTarGz(map[string]string{stDocsPath: fxDocsIndexHTML})

const fxDocsIndexHTML = "<!doctype html><title>contract docs</title>\n"

// fxChangelogMd is the changelog of the changelog state and of the first
// release of the two-releases state.
const fxChangelogMd = "# Changelog\n\n## 2100.1.0\n\n- A contract entry.\n"

// fxNextChangelogMd is the changelog of the second release: one more entry.
const fxNextChangelogMd = "# Changelog\n\n## 2100.2.0\n\n- A second contract entry.\n\n" +
	"## 2100.1.0\n\n- A contract entry.\n"

var (
	fxChangelogBundle       = fxTarGz(map[string]string{stChangelogFile: fxChangelogMd})
	fxReleaseDocsBundle     = fxTarGz(map[string]string{stChangelogFile: fxChangelogMd})
	fxNextReleaseDocsBundle = fxTarGz(map[string]string{stChangelogFile: fxNextChangelogMd})
)

// --- the markdown and API-docs bundles ---

const (
	// A user-flows site: markdown stories, versions are commit hashes.
	stUserflowsSite = "@userflows/contract-userflows"
	// The older version, published from the other branch.
	stUserflowsOtherVersion = "1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d7e8f9a0b"
	// The newest version, published from main: it holds every story.
	stUserflowsVersion     = "9f8e7d6c5b4a39281706f5e4d3c2b1a098765432"
	stUserflowsOtherBranch = "feature/other"
	stUserflowsRepository  = "contract-userflows-service"
	stUserflowsReadme      = "README.md"
	stUserflowsFirstStory  = "alpha/first-story/user-story.md"
	stUserflowsSecondStory = "beta/second-story/user-story.md"
	stUserflowsThirdStory  = "third-story/user-story.md"
	stUserflowsScreenshot  = "alpha/first-story/screenshot.png"

	fxUserflowsReadmeMd      = "# Contract user flows\n\nThe stories of the contract service.\n"
	fxUserflowsOtherReadmeMd = "# Contract user flows\n\nAn earlier draft.\n"
	fxUserflowsSecondStoryMd = "# Second story\n\nThe operator filters the list.\n"
	fxUserflowsThirdStoryMd  = "# Third story\n\nA story in no category.\n"

	// An API-docs site: one OpenAPI document per version.
	stApidocsSite       = "@apidocs/contract-service"
	stApidocsVersion    = "2100.1.0"
	stApidocsPath       = "openapi.yml"
	stApidocsRepository = "contract-service"
)

// fxUserflowsScreenshotBytes is a 1x1 transparent PNG that decodes (70 bytes).
var fxUserflowsScreenshotBytes = fxMustHex("" +
	"89504e470d0a1a0a0000000d49484452000000010000000108060000001f15c489" +
	"0000000d4944415478da636460f85f0f0002870180eb47ba92" +
	"0000000049454e44ae426082")

func fxMustHex(s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil {
		panic(err)
	}
	return b
}

// fxUserflowsFiles are the files of the newest user-flows bundle: two
// categories with one story each, and one story in no category.
var fxUserflowsFiles = map[string][]byte{
	stUserflowsReadme:      []byte(fxUserflowsReadmeMd),
	stUserflowsFirstStory:  []byte(fxUserflowsFirstStoryMd),
	stUserflowsScreenshot:  fxUserflowsScreenshotBytes,
	stUserflowsSecondStory: []byte(fxUserflowsSecondStoryMd),
	stUserflowsThirdStory:  []byte(fxUserflowsThirdStoryMd),
}

var (
	fxUserflowsBundle = fxTarGzBytes(fxUserflowsFiles)
	// The older bundle, from the other branch: the README only.
	fxUserflowsOtherBundle = fxTarGz(map[string]string{stUserflowsReadme: fxUserflowsOtherReadmeMd})
	fxApidocsBundle        = fxTarGz(map[string]string{stApidocsPath: fxApidocsOpenapiYml})
)

// --- the routes bundles ---

const (
	// The site of the landing app's route map and screenshot freezes.
	stRoutesSite             = "@routes/qits-landing"
	stRoutesVersion          = "2026.1109.73025"
	stRoutesViewportsVersion = "2026.1111.50732"
	stRoutesManifest         = "manifest.json"

	fxRoutesFreezeSpec          = "src/app/routes/projects/[slug]/repositories/project-repositories.page.browser.spec.ts"
	fxRoutesFreeze              = fxRoutesFreezeSpec + "/loaded.html"
	fxRoutesErrorFreeze         = fxRoutesFreezeSpec + "/error.html"
	fxRoutesComponentSpec       = "src/app/layout/page-layout/page-layout.browser.spec.ts"
	fxRoutesComponentFreeze     = fxRoutesComponentSpec + "/slots.html"
	fxRoutesFont                = "assets/inter-latin-400-normal.woff2"
	fxRoutesLoadedPhoneFreeze   = fxRoutesFreezeSpec + "/loaded-phone.html"
	fxRoutesLoadedTabletFreeze  = fxRoutesFreezeSpec + "/loaded-tablet.html"
	fxRoutesLoadedDesktopFreeze = fxRoutesFreezeSpec + "/loaded-desktop.html"
	fxRoutesEmptyDesktopFreeze  = fxRoutesFreezeSpec + "/empty-desktop.html"
)

// The metadata of the landing app's publish: no branch, a content hash, the
// commit and the repository.
var stRoutesMetadata = map[string]string{
	stContentHashKey: "sha256:" + strings.Repeat("e", 64),
	stCommitKey:      strings.Repeat("f", 40),
	stRepositoryKey:  "qits-landing-app",
}

// fxRoutesFontBytes stands in for the font of the freezes: the woff2 magic
// and a few bytes. It is not a real font.
var fxRoutesFontBytes = []byte{'w', 'O', 'F', '2', 0x00, 0x01, 0x00, 0x00, 0xca, 0xfe}

// fxFreezeHTML is one screenshot freeze as the landing app writes it: a page
// with inline style only. The font path goes up one "../" per directory of
// the freeze.
func fxFreezeHTML(file, heading string) string {
	toRoot := strings.Repeat("../", strings.Count(file, "/"))
	return "<!doctype html>\n" +
		"<html lang=\"en\"><head><meta charset=\"utf-8\"><style>\n" +
		"@font-face { font-family: \"Inter Test\"; font-weight: 400; src: url(\"" +
		toRoot +
		fxRoutesFont +
		"\") format(\"woff2\"); }\n" +
		"body { margin: 0px; font-family: \"Inter Test\", sans-serif; }\n" +
		"</style></head><body><main><h1>" +
		heading +
		"</h1><a href=\"/projects/qits/repositories\">Repositories</a></main></body></html>\n"
}

// fxRoutesFiles are the files of the routes bundle: the manifest, three
// freezes and the font.
var fxRoutesFiles = map[string][]byte{
	stRoutesManifest:        []byte(fxRoutesManifestJSON),
	fxRoutesFreeze:          []byte(fxFreezeHTML(fxRoutesFreeze, "qits-landing-app")),
	fxRoutesErrorFreeze:     []byte(fxFreezeHTML(fxRoutesErrorFreeze, "Could not load")),
	fxRoutesComponentFreeze: []byte(fxFreezeHTML(fxRoutesComponentFreeze, "Slots")),
	fxRoutesFont:            fxRoutesFontBytes,
}

// fxRoutesViewportsFiles are the files of the routes bundle with kinds and
// viewports: the manifest, every freeze it names, and the font. Four of the
// names are longer than 100 bytes, so the tar holds PAX headers.
var fxRoutesViewportsFiles = map[string][]byte{
	stRoutesManifest:            []byte(fxRoutesViewportsManifestJSON),
	fxRoutesLoadedPhoneFreeze:   []byte(fxFreezeHTML(fxRoutesLoadedPhoneFreeze, "qits-landing-app")),
	fxRoutesLoadedTabletFreeze:  []byte(fxFreezeHTML(fxRoutesLoadedTabletFreeze, "qits-landing-app")),
	fxRoutesLoadedDesktopFreeze: []byte(fxFreezeHTML(fxRoutesLoadedDesktopFreeze, "qits-landing-app")),
	fxRoutesEmptyDesktopFreeze:  []byte(fxFreezeHTML(fxRoutesEmptyDesktopFreeze, "No repositories")),
	fxRoutesErrorFreeze:         []byte(fxFreezeHTML(fxRoutesErrorFreeze, "Could not load")),
	fxRoutesComponentFreeze:     []byte(fxFreezeHTML(fxRoutesComponentFreeze, "Slots")),
	fxRoutesFont:                fxRoutesFontBytes,
}

var (
	fxRoutesBundle          = fxTarGzBytes(fxRoutesFiles)
	fxRoutesViewportsBundle = fxTarGzBytes(fxRoutesViewportsFiles)
)

// --- the contracts bundles ---

const (
	// The site a service publishes its entity map under: @contracts/<application>.
	stContractsSite        = "@contracts/qits-projects"
	stGithostContractsSite = "@contracts/qits-githost"
)

// The metadata of the two contracts publishes: the shape of the routes
// metadata, each with a hash and a commit of its own.
var (
	stContractsMetadata = map[string]string{
		stContentHashKey: "sha256:" + strings.Repeat("b", 64),
		stCommitKey:      strings.Repeat("a", 40),
		stRepositoryKey:  "qits-projects-service",
	}
	stGithostContractsMetadata = map[string]string{
		stContentHashKey: "sha256:" + strings.Repeat("c", 64),
		stCommitKey:      strings.Repeat("9", 40),
		stRepositoryKey:  "qits-githost-service",
	}
)

// fxContractsFiles are the files of the qits-projects contracts bundle: the
// entity map, the golden-master index and its one answer file.
var fxContractsFiles = map[string]string{
	stContractsEntities: fxContractsEntitiesJSON,
	stGoldenIndexPath:   fxProjectsGoldenIndexJSON,
	"golden-masters/a-project-exists/listProjects.json": fxProjectsListProjectsJSON,
}

// fxGithostContractsFiles are the files of the qits-githost contracts
// bundle: contracts.json, the entity map, the index and its two answer files.
var fxGithostContractsFiles = map[string]string{
	"contracts.json":    fxGithostContractsJSON,
	stContractsEntities: fxGithostEntitiesJSON,
	stGoldenIndexPath:   fxGithostGoldenIndexJSON,
	"golden-masters/a-git-project-exists/listGitProjects.json":             fxGithostListGitProjectsJSON,
	"golden-masters/a-git-project-with-a-repository/getGitRepository.json": fxGithostGetGitRepositoryJSON,
}

var (
	fxContractsBundle        = fxTarGz(fxContractsFiles)
	fxGithostContractsBundle = fxTarGz(fxGithostContractsFiles)
)

// --- the text of the bundles, copied from the Java text blocks ---

// The story the reader shows in full: a mermaid block and an image next to it.
const fxUserflowsFirstStoryMd = "" +
	"# First story\n" +
	"\n" +
	"The operator opens the page and sees the flow.\n" +
	"\n" +
	"```mermaid\n" +
	"graph LR\n" +
	"  a --> b\n" +
	"```\n" +
	"\n" +
	"![screenshot](screenshot.png)\n"

// The one OpenAPI document of the API-docs site.
const fxApidocsOpenapiYml = `openapi: 3.0.3
info:
  title: contract-service
  version: 2100.1.0
paths:
  /contract/api/things:
    get:
      operationId: listThings
      summary: Lists the things
      responses:
        "200":
          description: The things
          content:
            application/json:
              schema:
                type: array
                items:
                  type: string
`

// The route map of the landing app: route tree, freezes with their records, byRoute.
var fxRoutesManifestJSON = fmt.Sprintf(""+
	"{\"routes\":[{\"path\":\"\",\"fullPath\":\"\",\"children\":["+
	"{\"path\":\"\",\"fullPath\":\"\",\"redirectTo\":\"projects\"},"+
	"{\"path\":\"projects\",\"fullPath\":\"projects\"},"+
	"{\"path\":\"projects/:slug/repositories\",\"fullPath\":\"projects/:slug/repositories\"},"+
	"{\"path\":\"projects/:slug/workspaces\",\"fullPath\":\"projects/:slug/workspaces\","+
	"\"redirectTo\":\"projects/:slug/agents\"},"+
	"{\"path\":\"**\",\"fullPath\":\"**\"}]}],"+
	"\"freezes\":["+
	"{\"file\":\"%[1]s\",\"spec\":\"%[2]s\","+
	"\"test\":\"PageLayoutComponent (screenshots) > fills every slot\",\"name\":\"slots\",\"route\":null,"+
	"\"records\":[]},"+
	"{\"file\":\"%[3]s\",\"spec\":\"%[4]s\","+
	"\"test\":\"ProjectRepositoriesPage (screenshots) > marks the page as loading, then as failed to load\","+
	"\"name\":\"error\",\"route\":\"projects/:slug/repositories\","+
	"\"records\":[{\"provider\":\"qits-projects-service\",\"state\":\"a project exists\","+
	"\"operationId\":\"listProjects\"}]},"+
	"{\"file\":\"%[5]s\",\"spec\":\"%[4]s\","+
	"\"test\":\"ProjectRepositoriesPage (screenshots) > lists the project's repositories\","+
	"\"name\":\"loaded\",\"route\":\"projects/:slug/repositories\","+
	"\"records\":[{\"provider\":\"qits-projects-service\",\"state\":\"a project exists\","+
	"\"operationId\":\"listProjects\"},"+
	"{\"provider\":\"qits-projects-service\",\"state\":\"a project with repositories\","+
	"\"operationId\":\"listProjectRepositories\"}]}],"+
	"\"byRoute\":{\"projects/:slug/repositories\":[\"%[3]s\",\"%[5]s\"]}}\n",
	fxRoutesComponentFreeze, fxRoutesComponentSpec, fxRoutesErrorFreeze, fxRoutesFreezeSpec, fxRoutesFreeze)

// The same route tree; every route freeze carries its kind and its viewport.
var fxRoutesViewportsManifestJSON = fmt.Sprintf(""+
	"{\"routes\":[{\"path\":\"\",\"fullPath\":\"\",\"children\":["+
	"{\"path\":\"\",\"fullPath\":\"\",\"redirectTo\":\"projects\"},"+
	"{\"path\":\"projects\",\"fullPath\":\"projects\"},"+
	"{\"path\":\"projects/:slug/repositories\",\"fullPath\":\"projects/:slug/repositories\"},"+
	"{\"path\":\"projects/:slug/workspaces\",\"fullPath\":\"projects/:slug/workspaces\","+
	"\"redirectTo\":\"projects/:slug/agents\"},"+
	"{\"path\":\"**\",\"fullPath\":\"**\"}]}],"+
	"\"freezes\":["+
	"{\"file\":\"%[1]s\",\"spec\":\"%[2]s\","+
	"\"test\":\"PageLayoutComponent (screenshots) > fills every slot\",\"name\":\"slots\",\"route\":null,"+
	"\"records\":[]},"+
	"{\"file\":\"%[3]s\",\"spec\":\"%[4]s\","+
	"\"test\":\"ProjectRepositoriesPage (screenshots) > says the project has no repositories\","+
	"\"name\":\"empty\",\"kind\":\"NO_DATA\",\"viewport\":\"DESKTOP\",\"route\":\"projects/:slug/repositories\","+
	"\"records\":[{\"provider\":\"qits-projects-service\",\"state\":\"a project exists\","+
	"\"operationId\":\"listProjects\"},"+
	"{\"provider\":\"qits-projects-service\",\"state\":\"a project without repositories\","+
	"\"operationId\":\"listProjectRepositories\"}]},"+
	"{\"file\":\"%[5]s\",\"spec\":\"%[4]s\","+
	"\"test\":\"ProjectRepositoriesPage (screenshots) > marks the page as loading, then as failed to load\","+
	"\"name\":\"error\",\"kind\":\"ERROR\",\"viewport\":null,\"route\":\"projects/:slug/repositories\","+
	"\"records\":[{\"provider\":\"qits-projects-service\",\"state\":\"a project exists\","+
	"\"operationId\":\"listProjects\"}]},"+
	"{\"file\":\"%[6]s\",\"spec\":\"%[4]s\","+
	"\"test\":\"ProjectRepositoriesPage (screenshots) > lists the project's repositories\","+
	"\"name\":\"loaded\",\"kind\":\"DATA\",\"viewport\":\"PHONE\",\"route\":\"projects/:slug/repositories\","+
	"\"records\":[{\"provider\":\"qits-projects-service\",\"state\":\"a project exists\","+
	"\"operationId\":\"listProjects\"},"+
	"{\"provider\":\"qits-projects-service\",\"state\":\"a project with repositories\","+
	"\"operationId\":\"listProjectRepositories\"}]},"+
	"{\"file\":\"%[7]s\",\"spec\":\"%[4]s\","+
	"\"test\":\"ProjectRepositoriesPage (screenshots) > lists the project's repositories\","+
	"\"name\":\"loaded\",\"kind\":\"DATA\",\"viewport\":\"TABLET\",\"route\":\"projects/:slug/repositories\","+
	"\"records\":[{\"provider\":\"qits-projects-service\",\"state\":\"a project exists\","+
	"\"operationId\":\"listProjects\"},"+
	"{\"provider\":\"qits-projects-service\",\"state\":\"a project with repositories\","+
	"\"operationId\":\"listProjectRepositories\"}]},"+
	"{\"file\":\"%[8]s\",\"spec\":\"%[4]s\","+
	"\"test\":\"ProjectRepositoriesPage (screenshots) > lists the project's repositories\","+
	"\"name\":\"loaded\",\"kind\":\"DATA\",\"viewport\":\"DESKTOP\",\"route\":\"projects/:slug/repositories\","+
	"\"records\":[{\"provider\":\"qits-projects-service\",\"state\":\"a project exists\","+
	"\"operationId\":\"listProjects\"},"+
	"{\"provider\":\"qits-projects-service\",\"state\":\"a project with repositories\","+
	"\"operationId\":\"listProjectRepositories\"}]}],"+
	"\"byRoute\":{\"projects/:slug/repositories\":[\"%[3]s\",\"%[5]s\",\"%[6]s\",\"%[7]s\",\"%[8]s\"]}}\n",
	fxRoutesComponentFreeze, fxRoutesComponentSpec, fxRoutesEmptyDesktopFreeze, fxRoutesFreezeSpec, fxRoutesErrorFreeze, fxRoutesLoadedPhoneFreeze, fxRoutesLoadedTabletFreeze, fxRoutesLoadedDesktopFreeze)

// The entity map of qits-projects (docs/entities.json): four entities.
const fxContractsEntitiesJSON = `{
  "formatVersion": 1,
  "application": "qits-projects",
  "entities": [
    {
      "entity": "eu.wohlben.qits.entities.domain.Project",
      "table": "project",
      "marking": "domain",
      "reason": null,
      "projectionOf": null,
      "knownGap": null,
      "dtos": [
        {
          "type": "eu.wohlben.qits.entities.dto.ProjectDto",
          "kind": "mapper",
          "via": null,
          "site": "ProjectMapper.toDto(Project)"
        }
      ],
      "operations": [
        {
          "operationId": "listProjects",
          "method": "GET",
          "path": "/projects",
          "dto": "eu.wohlben.qits.entities.dto.ProjectDto",
          "kind": "returns"
        },
        {
          "operationId": "getProject",
          "method": "GET",
          "path": "/projects/{projectId}",
          "dto": "eu.wohlben.qits.entities.dto.ProjectDto",
          "kind": "returns"
        }
      ]
    },
    {
      "entity": "eu.wohlben.qits.entities.domain.Repository",
      "table": "repository",
      "marking": "domain",
      "reason": null,
      "projectionOf": null,
      "knownGap": null,
      "dtos": [
        {
          "type": "eu.wohlben.qits.entities.dto.RepositoryDto",
          "kind": "mapper",
          "via": null,
          "site": "RepositoryMapper.toDto(Repository)"
        }
      ],
      "operations": [
        {
          "operationId": "listProjectRepositories",
          "method": "GET",
          "path": "/projects/{projectId}/repositories",
          "dto": "eu.wohlben.qits.entities.dto.RepositoryDto",
          "kind": "returns"
        }
      ]
    },
    {
      "entity": "eu.wohlben.qits.entities.entity.WorkEntity",
      "table": "work_entity",
      "marking": "domain",
      "reason": null,
      "projectionOf": null,
      "knownGap": null,
      "dtos": [
        {
          "type": "eu.wohlben.qits.entities.dto.WorkDto",
          "kind": "mapper",
          "via": null,
          "site": "WorkMapper.toDto(WorkEntity)"
        }
      ],
      "operations": [
        {
          "operationId": "getWork",
          "method": "GET",
          "path": "/work/{qualifiedId}",
          "dto": "eu.wohlben.qits.entities.dto.WorkDto",
          "kind": "returns"
        },
        {
          "operationId": "deleteWork",
          "method": "DELETE",
          "path": "/work/{qualifiedId}",
          "dto": null,
          "kind": "deletes"
        }
      ]
    },
    {
      "entity": "eu.wohlben.qits.entities.domain.LegacyPlacement",
      "table": "legacy_placement",
      "marking": "technical",
      "reason": "bookkeeping of a retired layout",
      "projectionOf": null,
      "knownGap": null,
      "dtos": [],
      "operations": []
    }
  ]
}
`

// The golden-master index of qits-projects: one state, one operation.
const fxProjectsGoldenIndexJSON = `{
  "formatVersion": 1,
  "provider": "qits-projects",
  "states": [
    {
      "name": "a project exists",
      "slug": "a-project-exists",
      "params": {
        "projectSlug": "qits"
      },
      "dependsOn": [],
      "operations": [
        {
          "operationId": "listProjects",
          "method": "GET",
          "path": "/projects/api/projects",
          "status": 200,
          "file": "a-project-exists/listProjects.json",
          "frozen": {
            "ids": [],
            "instants": [],
            "strings": [],
            "listFilteredTo": "$.entries"
          }
        }
      ]
    }
  ]
}
`

// The one answer file of that index.
const fxProjectsListProjectsJSON = `{
  "entries": [
    {
      "project": {
        "name": "qits",
        "slug": "qits",
        "description": "Seeded by the provider state 'a project exists'."
      }
    }
  ]
}
`

// contracts.json of the qits-githost bundle.
const fxGithostContractsJSON = `{
  "formatVersion": 1,
  "application": "qits-githost",
  "version": "2100.1.0",
  "packages": []
}
`

// The entity map of qits-githost: a projection of qits-projects:Project and one domain entity.
const fxGithostEntitiesJSON = `{
  "formatVersion": 1,
  "application": "qits-githost",
  "entities": [
    {
      "entity": "eu.wohlben.qits.githost.persistence.GitProject",
      "table": "git_project",
      "marking": "projection",
      "reason": null,
      "projectionOf": "qits-projects:Project",
      "knownGap": null,
      "dtos": [],
      "operations": []
    },
    {
      "entity": "eu.wohlben.qits.githost.persistence.GitRepository",
      "table": "git_repository",
      "marking": "domain",
      "reason": null,
      "projectionOf": null,
      "knownGap": null,
      "dtos": [
        {
          "type": "eu.wohlben.qits.githost.dto.GitRepositoryDto",
          "kind": "mapper",
          "via": null,
          "site": "GitRepositoryMapper.toDto(GitRepository)"
        }
      ],
      "operations": [
        {
          "operationId": "getGitRepository",
          "method": "GET",
          "path": "/githost/api/projects/{project}/repositories/{repository}",
          "dto": "eu.wohlben.qits.githost.dto.GitRepositoryDto",
          "kind": "returns"
        }
      ]
    }
  ]
}
`

// The golden-master index of qits-githost: two states; the second depends on the first and on a state of qits-projects.
const fxGithostGoldenIndexJSON = `{
  "formatVersion": 1,
  "provider": "qits-githost",
  "states": [
    {
      "name": "a git project exists",
      "slug": "a-git-project-exists",
      "params": {
        "project": "qits"
      },
      "dependsOn": [],
      "operations": [
        {
          "operationId": "listGitProjects",
          "method": "GET",
          "path": "/githost/api/projects",
          "status": 200,
          "file": "a-git-project-exists/listGitProjects.json",
          "frozen": {
            "ids": [],
            "instants": [],
            "strings": [],
            "listFilteredTo": "$.projects"
          }
        }
      ]
    },
    {
      "name": "a git project with a repository",
      "slug": "a-git-project-with-a-repository",
      "params": {
        "project": "qits",
        "repository": "qits-githost-service"
      },
      "dependsOn": [
        "a git project exists",
        {
          "provider": "qits-projects",
          "state": "a project exists"
        }
      ],
      "operations": [
        {
          "operationId": "getGitRepository",
          "method": "GET",
          "path": "/githost/api/projects/{project}/repositories/{repository}",
          "status": 200,
          "file": "a-git-project-with-a-repository/getGitRepository.json",
          "responseHeaders": {
            "Content-Type": "application/json"
          },
          "frozen": {
            "ids": [],
            "instants": [],
            "strings": [],
            "listFilteredTo": null
          }
        }
      ]
    }
  ]
}
`

// The first answer file of that index.
const fxGithostListGitProjectsJSON = `{
  "projects": [
    {
      "slug": "qits",
      "repositoryCount": 1
    }
  ]
}
`

// The second answer file of that index.
const fxGithostGetGitRepositoryJSON = `{
  "project": "qits",
  "name": "qits-githost-service",
  "defaultBranch": "main"
}
`

// --- the docs catalog ---

// stCatalogVersion is one version of a catalog site: when the Java class
// stamps it as published, and the repository it names ("" for none).
type stCatalogVersion struct {
	Version     string
	PublishedAt string
	Repository  string
}

// stCatalogSite is one site of the docs catalog, its versions oldest first.
type stCatalogSite struct {
	Name     string
	Versions []stCatalogVersion
}

// stDocsCatalog has one site per section of the landing app's docs page.
// Three sites have more than one version. qits-ci-service owns three sites,
// @qits/ui-components names two repositories, qits-storybook names none.
var stDocsCatalog = []stCatalogSite{
	{"@apidocs/qits-ci", []stCatalogVersion{
		{"2026.101.10000", "2026-01-01T01:00:00Z", "qits-ci-service"},
		{"2026.105.10000", "2026-01-06T01:00:00Z", "qits-ci-service"},
		{"2026.112.10000", "2026-01-13T01:00:00Z", "qits-ci-service"},
	}},
	{"@userflows/qits-events", []stCatalogVersion{{"2026.110.20000", "2026-01-11T02:00:00Z", "qits-events-service"}}},
	{"@guides/qits-platform", []stCatalogVersion{{"2026.103.30000", "2026-01-04T03:00:00Z", "qits-qits"}}},
	{"@contracts/qits-ci", []stCatalogVersion{{"2026.114.40000", "2026-01-15T04:00:00Z", "qits-ci-service"}}},
	{stRoutesSite, []stCatalogVersion{
		{"2026.108.50000", "2026-01-09T05:00:00Z", "qits-landing-app"},
		{"2026.116.50000", "2026-01-17T05:00:00Z", "qits-landing-app"},
	}},
	{"@changelog/qits-ci-service", []stCatalogVersion{{"2026.115.60000", "2026-01-16T06:00:00Z", "qits-ci-service"}}},
	{"@qits/ui-components", []stCatalogVersion{
		{"2026.102.70000", "2026-01-03T07:00:00Z", "qits-landing-app"},
		{"2026.113.70000", "2026-01-14T07:00:00Z", "qits-ui-components-jslib"},
	}},
	{"qits-storybook", []stCatalogVersion{{"1.0.0", "2026-01-02T08:00:00Z", ""}}},
}

// stCatalogTimes lists the fixed publish times of the catalog for the gap note.
func stCatalogTimes() string {
	var parts []string
	for _, site := range stDocsCatalog {
		for _, v := range site.Versions {
			parts = append(parts, site.Name+"@"+v.Version+" at "+v.PublishedAt)
		}
	}
	return strings.Join(parts, ", ")
}

func init() {
	stRegister("no docs bundle published for the coordinate", stDocsParams, nil)
	stRegister("a published docs site", stDocsParams, stContractDocsSite)

	stRegister("a docs site published from two branches", func() map[string]string {
		return map[string]string{"branch": stDocsBranch, "site": stDocsSite}
	}, func(c *states.Context) error {
		if err := stContractDocsSite(c); err != nil {
			return err
		}
		return stPublishDocs(c, stDocsSite, stDocsFeatureVersion, fxDocsBundle, map[string]string{stBranchKey: stDocsFeatureBranch})
	})

	stRegister("a docs site published with a content hash", func() map[string]string {
		return map[string]string{"hash": stDocsContentHash, "site": stDocsSite, "version": stDocsVersion}
	}, func(c *states.Context) error {
		return stPublishDocs(c, stDocsSite, stDocsVersion, fxDocsBundle,
			map[string]string{stBranchKey: stDocsBranch, stContentHashKey: stDocsContentHash})
	})

	stRegister("a docs catalog of every kind", func() map[string]string {
		params := map[string]string{}
		for i, site := range stDocsCatalog {
			params[fmt.Sprintf("site%d", i)] = site.Name
		}
		return params
	}, func(c *states.Context) error {
		for _, site := range stDocsCatalog {
			for _, v := range site.Versions {
				metadata := map[string]string{stBranchKey: stDocsBranch}
				if v.Repository != "" {
					metadata[stRepositoryKey] = v.Repository
				}
				if err := stPublishDocs(c, site.Name, v.Version, fxDocsBundle, metadata); err != nil {
					return err
				}
			}
		}
		return nil
	})
	states.NeedsFamily("a docs catalog of every kind", "docs", "publish times: "+stCatalogTimes())

	stRegister("an empty docs catalog", stNoParams, nil)

	stRegister("a docs catalog naming contract repositories", func() map[string]string {
		return map[string]string{"site0": stNamingRoutesSite, "site1": stNamingContractSite}
	}, func(c *states.Context) error {
		if err := stPublishDocs(c, stNamingRoutesSite, stDocsVersion, fxDocsBundle,
			map[string]string{stBranchKey: stDocsBranch, stRepositoryKey: stNamingRoutesRepo}); err != nil {
			return err
		}
		return stPublishDocs(c, stNamingContractSite, stDocsVersion, fxDocsBundle,
			map[string]string{stBranchKey: stDocsBranch, stRepositoryKey: stNamingContractRepo})
	})
	states.NeedsFamily("a docs catalog naming contract repositories", "docs",
		"publish times: "+stNamingRoutesSite+"@2100.1.0 at 2026-02-05T10:00:00Z, "+stNamingContractSite+"@2100.1.0 at 2026-02-06T11:00:00Z")

	const userflowsTimes = "publish times: " + stUserflowsSite + "@" + stUserflowsOtherVersion + " at 2026-02-01T08:00:00Z, @" +
		stUserflowsVersion + " at 2026-02-03T09:30:00Z"
	stRegister("a published markdown docs bundle", func() map[string]string { return stUserflowsParams(stUserflowsFirstStory) }, stUserflowsSiteTwoVersions)
	states.NeedsFamily("a published markdown docs bundle", "docs", userflowsTimes)
	stRegister("a published markdown docs bundle image", func() map[string]string { return stUserflowsParams(stUserflowsScreenshot) }, stUserflowsSiteTwoVersions)
	states.NeedsFamily("a published markdown docs bundle image", "docs", userflowsTimes)

	stRegister("a published apidocs bundle", func() map[string]string {
		return map[string]string{"path": stApidocsPath, "site": stApidocsSite, "version": stApidocsVersion}
	}, func(c *states.Context) error {
		return stPublishDocs(c, stApidocsSite, stApidocsVersion, fxApidocsBundle,
			map[string]string{stBranchKey: stDocsBranch, stRepositoryKey: stApidocsRepository})
	})
	states.NeedsFamily("a published apidocs bundle", "docs",
		"publish time: "+stApidocsSite+"@2100.1.0 at 2026-02-03T09:30:00Z")

	stRegister("a published routes bundle", func() map[string]string { return stRoutesParams(stRoutesVersion, stRoutesManifest) }, stRoutesBundle)
	stRegister("a published routes bundle freeze", func() map[string]string { return stRoutesParams(stRoutesVersion, fxRoutesFreeze) }, stRoutesBundle)
	stRegister("a published routes bundle font", func() map[string]string { return stRoutesParams(stRoutesVersion, fxRoutesFont) }, stRoutesBundle)
	stRegister("a published routes bundle with kinds and viewports", func() map[string]string {
		return stRoutesParams(stRoutesViewportsVersion, stRoutesManifest)
	}, func(c *states.Context) error {
		return stPublishDocs(c, stRoutesSite, stRoutesViewportsVersion, fxRoutesViewportsBundle, stRoutesMetadata)
	})

	stRegister("a published contracts bundle with an entity map", func() map[string]string {
		return stContractsParams(stContractsSite, stContractsEntities)
	}, func(c *states.Context) error {
		return stAll(c, stRoutesBundle, stContractsBundle)
	})
	twoBundles := func(c *states.Context) error {
		return stAll(c, stRoutesBundle, stContractsBundle, func(c *states.Context) error {
			return stPublishDocs(c, stGithostContractsSite, stDocsVersion, fxGithostContractsBundle, stGithostContractsMetadata)
		})
	}
	stRegister("a published contracts bundle with a golden-master index", func() map[string]string {
		return stContractsParams(stGithostContractsSite, stGoldenIndexPath)
	}, twoBundles)
	stRegister("a published contracts bundle a dependency points into", func() map[string]string {
		return stContractsParams(stContractsSite, stGoldenIndexPath)
	}, twoBundles)
	stRegister("a published contracts bundle with a projection entity", func() map[string]string {
		return stContractsParams(stGithostContractsSite, stContractsEntities)
	}, twoBundles)

	stRegister("a repository with published changelogs", stChangelogParams, func(c *states.Context) error {
		return stPublishDocs(c, stChangelogSite, stChangelogVersion, fxChangelogBundle, map[string]string{stBranchKey: stDocsBranch})
	})
	stRegister("a repository with no changelog", stChangelogParams, nil)

	stRegister("a docs site published by two releases", func() map[string]string {
		return map[string]string{"docsRepository": stRepoDocs, "docsSite": stDocsSite}
	}, func(c *states.Context) error {
		// The first release, then one read of it (that sets its access
		// time), then the second release, which nothing reads.
		if err := stPublishDocs(c, stDocsSite, stDocsVersion, fxReleaseDocsBundle, map[string]string{
			stRepositoryKey:     stChangelogRepo,
			stCommitKey:         strings.Repeat("a", 40),
			stReleaseRequestKey: "qits-contract-rr-1",
		}); err != nil {
			return err
		}
		if err := stExpect(c, states.Request{
			Method: "GET",
			Path:   stDocsVersionPath(stDocsSite, stDocsVersion) + "/" + stChangelogFile,
			Role:   stRoleAdmin,
		}, 200); err != nil {
			return err
		}
		return stPublishDocs(c, stDocsSite, stDocsFeatureVersion, fxNextReleaseDocsBundle, map[string]string{
			stRepositoryKey:     stChangelogRepo,
			stCommitKey:         strings.Repeat("b", 40),
			stReleaseRequestKey: "qits-contract-rr-2",
			stBranchKey:         stDocsBranch,
		})
	})
}

func stDocsParams() map[string]string {
	return map[string]string{"path": stDocsPath, "site": stDocsSite, "version": stDocsVersion}
}

func stChangelogParams() map[string]string {
	return map[string]string{"repository": stChangelogRepo, "version": stChangelogVersion}
}

func stUserflowsParams(path string) map[string]string {
	return map[string]string{"path": path, "site": stUserflowsSite, "version": stUserflowsVersion}
}

func stRoutesParams(version, path string) map[string]string {
	return map[string]string{"path": path, "site": stRoutesSite, "version": version}
}

func stContractsParams(site, path string) map[string]string {
	return map[string]string{"path": path, "site": site, "version": stDocsVersion}
}

// stDocsVersionPath is the path of one version of a site in the docs repository.
func stDocsVersionPath(site, version string) string {
	return "/artifacts/docs/" + stRepoDocs + "/" + site + "/-/" + version
}

// stPublishDocs publishes a bundle as a CI run does, with each metadata
// entry as an X-Artifacts-Meta-<key> header.
func stPublishDocs(c *states.Context, site, version string, bundle []byte, metadata map[string]string) error {
	header := make(map[string]string, len(metadata))
	for key, value := range metadata {
		header[stMetaHeaderPrefix+key] = value
	}
	return stExpect(c, states.Request{
		Method:      "PUT",
		Path:        stDocsVersionPath(site, version),
		ContentType: stDocsBundleType,
		Header:      header,
		Body:        bundle,
	}, 201)
}

// stContractDocsSite publishes contract-docs-site 2100.1.0 from main.
func stContractDocsSite(c *states.Context) error {
	return stPublishDocs(c, stDocsSite, stDocsVersion, fxDocsBundle, map[string]string{stBranchKey: stDocsBranch})
}

// stRoutesBundle publishes the routes bundle as the only version of its site.
func stRoutesBundle(c *states.Context) error {
	return stPublishDocs(c, stRoutesSite, stRoutesVersion, fxRoutesBundle, stRoutesMetadata)
}

// stContractsBundle publishes the qits-projects contracts bundle.
func stContractsBundle(c *states.Context) error {
	return stPublishDocs(c, stContractsSite, stDocsVersion, fxContractsBundle, stContractsMetadata)
}

// stUserflowsSiteTwoVersions publishes the older user-flows version from
// the other branch, then the newest from main.
func stUserflowsSiteTwoVersions(c *states.Context) error {
	if err := stPublishDocs(c, stUserflowsSite, stUserflowsOtherVersion, fxUserflowsOtherBundle,
		map[string]string{stBranchKey: stUserflowsOtherBranch, stRepositoryKey: stUserflowsRepository}); err != nil {
		return err
	}
	return stPublishDocs(c, stUserflowsSite, stUserflowsVersion, fxUserflowsBundle,
		map[string]string{stBranchKey: stDocsBranch, stRepositoryKey: stUserflowsRepository})
}
