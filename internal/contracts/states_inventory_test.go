package contracts_test

import (
	"qits.wohlben.eu/qits-artifacts-goservice/internal/contracts/states"
)

// The inventory states (internal/inventory, qits-3020). The Java service has
// no such API, so these states and their golden masters are this service's
// own: TestGoldenMasters records them under QITS_GOLDEN_UPDATE=true. The
// node mirror (qits-mirror-node-daemon) names them in its pacts.

const (
	// One file of each kind a node mirror caches: a maven jar and pom, an
	// npm tarball, and a Go version (.mod and .zip stored, .info derived).
	stInventoryFiles = "stored files a node mirror may cache"
	// One image: its manifest, config and layer.
	stInventoryDigests = "image digests a node mirror may cache"
	// The upstream is on, so neither list is complete: both answer 503.
	stInventoryMigrating = "an inventory while the store is still copied from the old service"
)

func init() {
	stRegister(stInventoryFiles, stNoParams, func(c *states.Context) error {
		return stAll(c,
			func(c *states.Context) error { return stDeployMavenJar(c, stMavenArtifact, stMavenVersion) },
			stContractMavenPom,
			stContractNpmPackage,
			func(c *states.Context) error { return stPublishGoMod(c, stGoModule) },
			func(c *states.Context) error {
				return stExpect(c, states.Request{
					Method:      "PUT",
					Path:        stGoBase(stGoModule) + ".zip",
					ContentType: "application/zip",
					Body:        fxGoModuleZip(stGoModule),
				}, 201)
			},
		)
	})
	stRegister(stInventoryDigests, stNoParams, stContractImage)

	// An old store that holds nothing: what matters is that it is on.
	stOldStores[stInventoryMigrating] = stOldStore{}
	stRegister(stInventoryMigrating, stNoParams, nil)
}
