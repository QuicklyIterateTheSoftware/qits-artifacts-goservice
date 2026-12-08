// Package purge is the application purge:
// POST /artifacts/api/applications/{application}/purge (java-surface.md, 17.5).
//
// STUB: the route is registered with its role and answers 501. The owner of
// this family replaces the handler; see AGENTS.md, "Building a family".
package purge

import (
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
)

// Family is this package's entry in internal/families.
func Family() app.Family { return app.Family{Name: "purge", Register: Register} }

// Register registers the route.
func Register(mux app.Mux, d *app.Deps) {
	mux.Handle("POST /artifacts/api/applications/{application}/purge", d.Roles(app.RoleSystem)(httpkit.NotImplemented("purge")))
}
