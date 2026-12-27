package contracts_test

import (
	"crypto/sha256"
	"fmt"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/contracts/states"
)

// The ci-baselines states: the blob API of the seeded ci-baselines repository.

const (
	// The repository that a contract baseline names in git.repository.name.
	stBaselineSource     = "contract-baselines-app"
	stBaselineUploadPath = "baselines/contract/uploaded.png"
	stBaselineHeldPath   = "baselines/contract/held.png"
	// The docs site that is published from a list of baselines (qits-5507).
	stBaselineSite = "@routes/" + stBaselineSource
)

var (
	// fxBaselineUploadPng is the PNG of the recorded upload.
	fxBaselineUploadPng = fxContractPng(0x3013_0001)
	// fxBaselineHeldPng is the PNG that the holding state stores.
	fxBaselineHeldPng = fxContractPng(0x3013_0002)

	// The two blobs of the listed site. The page is listed under two paths.
	fxListedPage = []byte("<!doctype html><title>contract page</title>\n")
	fxListedFont = []byte{'w', 'O', 'F', '2', 0x00, 0x01, 0x00, 0x00, 0x55, 0x07}

	// fxBaselineList is the list that a release sends.
	fxBaselineList = fmt.Sprintf(`{"files":[{"path":"pages/index.html","sha256":"%[1]s","size":%[2]d},`+
		`{"path":"pages/copy/index.html","sha256":"%[1]s","size":%[2]d},{"path":"assets/font.woff2","sha256":"%[3]s","size":%[4]d}]}`,
		fxSHA256(fxListedPage), len(fxListedPage), fxSHA256(fxListedFont), len(fxListedFont))

	// fxBaselineListHash is its content hash, as the release service makes it.
	fxBaselineListHash = fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(
		"assets/font.woff2\x00"+fxSHA256(fxListedFont)+"\n"+
			"pages/copy/index.html\x00"+fxSHA256(fxListedPage)+"\n"+
			"pages/index.html\x00"+fxSHA256(fxListedPage)+"\n")))
)

func stListedParams() map[string]string {
	return map[string]string{
		"repository":  stRepoBaselines,
		"site":        stBaselineSite,
		"version":     stDocsVersion,
		"pageSha256":  fxSHA256(fxListedPage),
		"fontSha256":  fxSHA256(fxListedFont),
		"contentHash": fxBaselineListHash,
	}
}

func init() {
	stRegister("a ci-baselines repository without the blob", func() map[string]string {
		return map[string]string{
			"repository":     stRepoBaselines,
			"id":             fxSHA256(fxBaselineUploadPng),
			"repositoryName": stBaselineSource,
			"path":           stBaselineUploadPath,
		}
	}, nil)

	stRegister("a ci-baselines repository holding a blob", func() map[string]string {
		return map[string]string{"repository": stRepoBaselines, "id": fxSHA256(fxBaselineHeldPng)}
	}, stHeldBaseline)

	stRegister("ci-baselines holds the listed blobs", stListedParams, func(c *states.Context) error {
		return stAll(c, stListedPage, func(c *states.Context) error {
			return stBaseline(c, "font/woff2", "assets/font.woff2", fxListedFont)
		})
	})
	stRegister("ci-baselines lacks a listed blob", stListedParams, stListedPage)
}

func stListedPage(c *states.Context) error {
	return stBaseline(c, "text/html", "pages/index.html", fxListedPage)
}

// stHeldBaseline uploads fxBaselineHeldPng.
func stHeldBaseline(c *states.Context) error {
	return stBaseline(c, "image/png", stBaselineHeldPath, fxBaselineHeldPng)
}

// stBaseline uploads one blob, as a CI run sends it.
func stBaseline(c *states.Context, media, path string, body []byte) error {
	return stExpect(c, states.Request{
		Method:      "POST",
		Path:        "/artifacts/api/repositories/" + stRepoBaselines + "/blobs",
		ContentType: media,
		Header: map[string]string{
			stMetaHeaderPrefix + stRepositoryKey: stBaselineSource,
			stMetaHeaderPrefix + "qits.path":     path,
		},
		Body: body,
	}, 201)
}
