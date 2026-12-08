// Package oci is the OCI registry: /v2/... (java-surface.md, Part 13; spike-distribution.md).
//
// STUB: the mount is registered and answers 501. The owner of this family
// replaces the handler; see AGENTS.md, "Building a family".
package oci

import (
	"net/http"
	"strings"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/ingress"
)

// Mount is the family's path prefix. The family routes everything below it
// itself, as the Java service does with its own route table: the catch-all
// 404 and the 405 for DELETE are this package's to answer.
const Mount = "/v2"

// Family is this package's entry in internal/families.
func Family() app.Family { return app.Family{Name: "oci", Register: Register} }

// Register registers the mount. Reads need no role: the gate has already
// asked for a valid credential.
func Register(mux app.Mux, d *app.Deps) {
	// Only a CI run publishes here. The guard refuses everyone else before
	// the route, in this family's body shape (Refuse).
	d.Guard.Claim(ingress.Surface{Prefix: Mount + "/", Methods: []string{http.MethodPost, http.MethodPatch, http.MethodPut}, Refuse: Refuse, Challenge: Challenge})
	h := httpkit.NotImplemented("oci")
	mux.Handle(Mount, h)
	mux.Handle(Mount+"/", h)
}

// Refuse is the body of a refused publish under /v2/: the registry's error
// envelope, with code UNAUTHORIZED for a 401 and DENIED for a 403.
func Refuse(w http.ResponseWriter, _ *http.Request, status int, message string) {
	code := "UNAUTHORIZED"
	if status == http.StatusForbidden {
		code = "DENIED"
	}
	httpkit.JSON(w, status, map[string]any{"errors": []map[string]string{{"code": code, "message": message}}})
}

// Challenge is the WWW-Authenticate value of a publish that carried no
// credential: a Bearer challenge that names /artifacts/token as the realm.
// Behind the gate it is rarely seen: the gate answers a caller with no
// credential first, naming /token.
func Challenge(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	host := ingress.Authority(r.Host)
	return `Bearer realm="` + scheme + "://" + host + ingress.RegistryTokenPath + `",service="` + host + `"`
}
