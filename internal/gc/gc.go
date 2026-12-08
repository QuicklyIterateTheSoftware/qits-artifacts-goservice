// Package gc is the garbage collection: plan and sweep under
// /artifacts/api/gc (java-surface.md, Parts 16 and 17). A sweep deletes
// files and their rows together, and never by walking the database alone.
//
// STUB: every route is registered with its roles and answers 501. The owner
// of this family replaces the handlers; see AGENTS.md, "Building a family".
// A sweep must hold app.Lock(ctx, pool, "gc:sweep"): two processes run during
// a deploy.
package gc

import (
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
)

// Family is this package's entry in internal/families. The Java service
// leaves GET /gc/repositories out of its API document.
func Family() app.Family {
	return app.Family{Name: "gc", Register: Register, Hidden: []string{"GET /artifacts/api/gc/repositories"}}
}

// Register registers the routes.
func Register(mux app.Mux, d *app.Deps) {
	stub := httpkit.NotImplemented("gc")
	mux.Handle("GET /artifacts/api/gc/plan", d.Read(stub))
	mux.Handle("POST /artifacts/api/gc/plan", d.Roles(app.RoleAdmin, app.RoleSystem)(stub))
	mux.Handle("GET /artifacts/api/gc/repositories", d.Read(stub))
	mux.Handle("POST /artifacts/api/gc/repositories", d.Roles(app.RoleAdmin, app.RoleSystem)(stub))
	mux.Handle("POST /artifacts/api/gc/sweep", d.Roles(app.RoleSystem)(stub))
}
