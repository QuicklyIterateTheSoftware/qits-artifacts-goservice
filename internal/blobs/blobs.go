// Package blobs is the generic blob store of the ci-* repositories
// (ci-screenshots, ci-videos, ci-baselines): upload, read and list under
// /artifacts/api/repositories/{repo}/blobs (java-surface.md, 14.1).
//
// STUB: every route is registered with its roles and answers 501. The owner
// of this family replaces the handlers; see AGENTS.md, "Building a family".
package blobs

import (
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
)

// Family is this package's entry in internal/families.
func Family() app.Family { return app.Family{Name: "blobs", Register: Register} }

// Register registers the routes. An upload is a CI run's; the PublishGuard
// does not cover /artifacts/api, so the role check is on the route.
func Register(mux app.Mux, d *app.Deps) {
	stub := httpkit.NotImplemented("blobs")
	mux.Handle("POST /artifacts/api/repositories/{repo}/blobs", d.Roles(app.RoleCIRun)(stub))
	mux.Handle("GET /artifacts/api/repositories/{repo}/blobs", d.Read(stub))
	mux.Handle("GET /artifacts/api/repositories/{repo}/blobs/{id}", d.Read(stub))
	mux.Handle("HEAD /artifacts/api/repositories/{repo}/blobs/{id}", d.Read(stub))
}
