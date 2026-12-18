package mirror

import (
	"sync"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/oci"
)

const (
	prefixCanonical = "/artifacts/api/mirror"
	prefixAlias     = "/mirror/api"
)

// Hidden lists the temporary /mirror/api cutover aliases removed in Phase 5.
var Hidden = []string{
	"GET " + prefixAlias + "/repositories",
	"GET " + prefixAlias + "/repositories/{repository}/packages",
	"DELETE " + prefixAlias + "/repositories/{repository}/entries",
	"GET " + prefixAlias + "/upstreams",
	"POST " + prefixAlias + "/gc/sweep",
}

// Family is this package's entry in internal/families.
func Family() app.Family {
	return app.Family{
		Name:     "mirror",
		Register: Register,
		Hidden:   Hidden,
	}
}

type handler struct {
	d       *app.Deps
	sweepMu sync.Mutex
}

// Register wires the mirror explorer, invalidation, upstream listing, and
// eviction sweep routes under /artifacts/api/mirror/... and temporarily aliases
// /mirror/api/... until all estate callers roll forward.
func Register(mux app.Mux, d *app.Deps) {
	h := &handler{d: d}

	// Canonical routes under /artifacts/api/mirror/...
	mux.Handle("GET "+prefixCanonical+"/repositories", d.Read(h.wrap(h.listRepositories)))
	mux.Handle("GET "+prefixCanonical+"/repositories/{repository}/packages", d.Read(h.wrap(h.listRepositoryPackages)))
	mux.Handle("DELETE "+prefixCanonical+"/repositories/{repository}/entries",
		d.Roles(app.RoleAdmin, "qits:admin-agent", "qits:desk-admin", "qits:desk", app.RoleSystem)(h.wrap(h.evictCacheEntry)))
	mux.Handle("GET "+prefixCanonical+"/upstreams", d.Read(h.wrap(h.listUpstreams)))
	mux.Handle("POST "+prefixCanonical+"/gc/sweep", d.Roles(app.RoleSystem)(h.wrap(h.sweepGC)))

	// Temporary cutover aliases under /mirror/api/...
	mux.Handle("GET "+prefixAlias+"/repositories", d.Read(h.wrap(h.listRepositories)))
	mux.Handle("GET "+prefixAlias+"/repositories/{repository}/packages", d.Read(h.wrap(h.listRepositoryPackages)))
	mux.Handle("DELETE "+prefixAlias+"/repositories/{repository}/entries",
		d.Roles(app.RoleAdmin, "qits:admin-agent", "qits:desk-admin", "qits:desk", app.RoleSystem)(h.wrap(h.evictCacheEntry)))
	mux.Handle("GET "+prefixAlias+"/upstreams", d.Read(h.wrap(h.listUpstreams)))
	mux.Handle("POST "+prefixAlias+"/gc/sweep", d.Roles(app.RoleSystem)(h.wrap(h.sweepGC)))

	// Ensure oci singleton is initialized alongside mirror routes when registered.
	_, _ = oci.For(d)
}
