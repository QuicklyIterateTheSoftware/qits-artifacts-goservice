package contracts_test

import (
	"qits.wohlben.eu/qits-artifacts-goservice/internal/contracts/states"
)

// The ci-baselines states: the blob API of the seeded ci-baselines repository.

const (
	// The repository that a contract baseline names in git.repository.name.
	stBaselineSource     = "contract-baselines-app"
	stBaselineUploadPath = "baselines/contract/uploaded.png"
	stBaselineHeldPath   = "baselines/contract/held.png"
)

var (
	// fxBaselineUploadPng is the PNG of the recorded upload.
	fxBaselineUploadPng = fxContractPng(0x3013_0001)
	// fxBaselineHeldPng is the PNG that the holding state stores.
	fxBaselineHeldPng = fxContractPng(0x3013_0002)
)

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
	}, func(c *states.Context) error {
		// The Java class calls the upload service directly. This is the
		// same upload through the API, as a CI run sends it.
		return stExpect(c, states.Request{
			Method:      "POST",
			Path:        "/artifacts/api/repositories/" + stRepoBaselines + "/blobs",
			ContentType: "image/png",
			Header: map[string]string{
				stMetaHeaderPrefix + stRepositoryKey: stBaselineSource,
				stMetaHeaderPrefix + "qits.path":     stBaselineHeldPath,
			},
			Body: fxBaselineHeldPng,
		}, 201)
	})
}
