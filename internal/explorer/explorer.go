// Package explorer is the browse API under /artifacts/api: the lists the
// landing app's artifacts pages read, and the store summary
// (java-surface.md, 15.5 and 14.4).
//
// STUB: every route is registered with its roles and answers 501. The owner
// of this family replaces the handlers; see AGENTS.md, "Building a family".
package explorer

import (
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
)

// Routes are the explorer's reads. All take the four read roles.
var Routes = []string{
	"GET /artifacts/api/repositories/{repo}/images",
	"GET /artifacts/api/repositories/{repo}/images/{image}/tags",
	"GET /artifacts/api/repositories/{repo}/images/{image}/manifests",
	"GET /artifacts/api/repositories/{repo}/packages",
	"GET /artifacts/api/repositories/{repo}/packages/{package}/versions",
	"GET /artifacts/api/repositories/{repo}/maven-packages",
	"GET /artifacts/api/repositories/{repo}/maven-packages/{coordinate}/versions",
	"GET /artifacts/api/repositories/{repo}/daemons",
	"GET /artifacts/api/repositories/{repo}/daemons/{daemon}/versions",
	"GET /artifacts/api/repositories/{repo}/docs",
	"GET /artifacts/api/repositories/{repo}/docs/{site}/versions",
	"GET /artifacts/api/store/summary",
}

// Family is this package's entry in internal/families.
func Family() app.Family { return app.Family{Name: "explorer", Register: Register} }

// Register registers the routes.
func Register(mux app.Mux, d *app.Deps) {
	stub := d.Read(httpkit.NotImplemented("explorer"))
	for _, pattern := range Routes {
		mux.Handle(pattern, stub)
	}
}
