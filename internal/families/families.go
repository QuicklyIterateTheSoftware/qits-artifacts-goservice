// Package families lists every family of the service, once. main and the
// tests take the list from here. A new family is one line.
package families

import (
	"qits.wohlben.eu/qits-artifacts-goservice/internal/apk"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/contenthash"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/daemons"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/docs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/explorer"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gomod"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/huggingface"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/inventory"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/maven"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/mirror"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/npm"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/oci"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/purge"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/pypi"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/releaseorigin"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/sbom"
)

// All returns every family, in the order their routes are registered.
func All() []app.Family {
	return []app.Family{
		repositories.Family(),
		maven.Family(),
		npm.Family(),
		gomod.Family(),
		oci.Family(),
		docs.Family(),
		sbom.Family(),
		daemons.Family(),
		contenthash.Family(),
		blobs.Family(),
		explorer.Family(),
		releaseorigin.Family(),
		gc.Family(),
		purge.Family(),
		inventory.Family(),
		apk.Family(),
		mirror.Family(),
		pypi.Family(),
		huggingface.Family(),
	}
}
