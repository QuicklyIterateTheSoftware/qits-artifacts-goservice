// Package daemons is the daemon binaries: /artifacts/daemons/<name>/<version> (java-surface.md, 15.3).
//
// STUB: the mount is registered and answers 501. The owner of this family
// replaces the handler; see AGENTS.md, "Building a family".
package daemons

import (
	"net/http"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/ingress"
)

// Mount is the family's path prefix. The family routes everything below it
// itself, as the Java service does with its own route table: the catch-all
// 404 and the 405 for DELETE are this package's to answer.
const Mount = "/artifacts/daemons"

// Family is this package's entry in internal/families.
func Family() app.Family { return app.Family{Name: "daemons", Register: Register} }

// Register registers the mount. Reads need no role: the gate has already
// asked for a valid credential.
func Register(mux app.Mux, d *app.Deps) {
	// Only a CI run publishes here. The guard refuses everyone else before
	// the route, in this family's body shape (Refuse).
	d.Guard.Claim(ingress.Surface{Prefix: Mount + "/", Methods: []string{http.MethodPut}, Refuse: Refuse})
	h := httpkit.NotImplemented("daemons")
	mux.Handle(Mount, h)
	mux.Handle(Mount+"/", h)
}

// Refuse is the body of a refused publish on this surface: plain text, the
// sentence and a newline.
var Refuse ingress.Refusal = ingress.RefusePlain
