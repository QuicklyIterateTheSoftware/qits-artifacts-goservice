package mirror

import (
	"sync"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/apigen"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/oci"
	"qits.wohlben.eu/qits-integrations-golib/apicall"
)

// Family is this package's entry in internal/families.
func Family() app.Family {
	return app.Family{
		Name:     "mirror",
		Register: Register,
	}
}

type handler struct {
	d       *app.Deps
	sweepMu sync.Mutex
}

// Register wires the mirror explorer, invalidation, upstream listing, and
// eviction sweep routes under /artifacts/api/mirror/....
func Register(mux app.Mux, d *app.Deps) {
	h := &handler{d: d}

	evictors := []string{app.RoleAdmin, "qits:admin-agent", "qits:desk-admin", "qits:desk", app.RoleSystem}
	gate := apicall.Roles(d.Roles, map[apicall.Operation][]string{
		apigen.OpListMirrorRepositories:       app.ReadRoles,
		apigen.OpListMirrorRepositoryPackages: app.ReadRoles,
		apigen.OpEvictCacheEntry:              evictors,
		apigen.OpListMirrorUpstreams:          app.ReadRoles,
		apigen.OpSweepMirrorGc:                {app.RoleSystem},
	})
	wire := apicall.Options{NoNewline: true, ContentLength: true}
	apigen.RegisterMirrorExplorer(mux, h, gate, d.Failed, wire)
	apigen.RegisterMirrorGC(mux, h, gate, d.Failed, wire)

	// Ensure oci singleton is initialized alongside mirror routes when registered.
	_, _ = oci.For(d)
}
