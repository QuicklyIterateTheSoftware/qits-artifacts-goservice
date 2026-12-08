// Package contenthash is the content-hash reads: /artifacts/content-hashes/... , GET and HEAD only (java-surface.md, 15.4).
//
// STUB: the mount is registered and answers 501. The owner of this family
// replaces the handler; see AGENTS.md, "Building a family".
package contenthash

import (
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
)

// Mount is the family's path prefix. The family routes everything below it
// itself, as the Java service does with its own route table: the catch-all
// 404 and the 405 for DELETE are this package's to answer.
const Mount = "/artifacts/content-hashes"

// Family is this package's entry in internal/families.
func Family() app.Family { return app.Family{Name: "contenthash", Register: Register} }

// Register registers the mount. Reads need no role: the gate has already
// asked for a valid credential.
func Register(mux app.Mux, d *app.Deps) {
	h := httpkit.NotImplemented("contenthash")
	mux.Handle(Mount, h)
	mux.Handle(Mount+"/", h)
}
