// Package npm is the hosted npm registry: /artifacts/npm/<repository>/... (java-surface.md, Part 11).
//
// STUB: the mount is registered and answers 501. The owner of this family
// replaces the handler; see AGENTS.md, "Building a family".
package npm

import (
	"net/http"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/ingress"
)

// Mount is the family's path prefix. The family routes everything below it
// itself, as the Java service does with its own route table: the catch-all
// 404 and the 405 for DELETE are this package's to answer.
const Mount = "/artifacts/npm"

// Family is this package's entry in internal/families.
func Family() app.Family { return app.Family{Name: "npm", Register: Register} }

// Register registers the mount. Reads need no role: the gate has already
// asked for a valid credential.
func Register(mux app.Mux, d *app.Deps) {
	// Only a CI run publishes here. The guard refuses everyone else before
	// the route, in this family's body shape (Refuse).
	d.Guard.Claim(ingress.Surface{Prefix: Mount + "/", Methods: []string{http.MethodPut}, Refuse: Refuse})
	h := httpkit.NotImplemented("npm")
	mux.Handle(Mount, h)
	mux.Handle(Mount+"/", h)
}

// Refuse is the body of a refused publish on this surface: {"error":"<sentence>"}.
func Refuse(w http.ResponseWriter, _ *http.Request, status int, message string) {
	httpkit.JSON(w, status, map[string]string{"error": message})
}
