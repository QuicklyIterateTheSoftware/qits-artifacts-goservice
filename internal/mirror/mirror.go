package mirror

import (
	"sync"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/oci"
)

const prefixCanonical = "/artifacts/api/mirror"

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

	// Canonical routes under /artifacts/api/mirror/...
	mux.Handle("GET "+prefixCanonical+"/repositories", d.Read(h.wrap(h.listRepositories)))
	mux.Handle("GET "+prefixCanonical+"/repositories/{repository}/packages", d.Read(h.wrap(h.listRepositoryPackages)))
	mux.Handle("DELETE "+prefixCanonical+"/repositories/{repository}/entries",
		d.Roles(app.RoleAdmin, "qits:admin-agent", "qits:desk-admin", "qits:desk", app.RoleSystem)(h.wrap(h.evictCacheEntry)))
	mux.Handle("GET "+prefixCanonical+"/upstreams", d.Read(h.wrap(h.listUpstreams)))
	mux.Handle("POST "+prefixCanonical+"/gc/sweep", d.Roles(app.RoleSystem)(h.wrap(h.sweepGC)))

	// Ensure oci singleton is initialized alongside mirror routes when registered.
	_, _ = oci.For(d)
}
