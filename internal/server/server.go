// Package server builds the service's HTTP handler: every family's routes,
// health and the API document under /artifacts/q, and what runs in front of
// all routes (the publish guard and the body ceiling). The gate in front of
// this handler is internal/ingress, put on in main and in testkit.
package server

import (
	"net/http"

	"qits.wohlben.eu/qits-artifacts-goservice/docs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/apidocs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/ingress"
	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
)

// Prefix is where health and the API document live: /artifacts/q.
const Prefix = "/artifacts"

// New builds the whole handler behind the gate:
//
//	httpx.Middleware   trace, caller and causation headers, metrics
//	body ceiling       a declared length over the ceiling: the bare 413
//	publish guard      only a CI run publishes on a wire surface
//	the routes
func New(d *app.Deps, probes *health.Registry, families []app.Family) http.Handler {
	mux := http.NewServeMux()
	Register(mux, d, probes, families)
	var h http.Handler = mux
	h = d.Guard.Middleware(h)
	h = httpkit.BodyCeiling(d.Config.Limits.Body, h)
	h = httpkit.CleanPaths(h)
	return httpx.Middleware(h)
}

// Register registers every route of the service on mux.
func Register(mux app.Mux, d *app.Deps, probes *health.Registry, families []app.Family) {
	q := http.NewServeMux()
	probes.Register(q)
	// The API document and swagger-ui, where the Java service has them.
	apidocs.Register(q, "/q", Prefix+"/q", docs.OpenAPI)
	// Being served means being started: main has migrated and the families
	// have started before the listeners open.
	q.HandleFunc("GET /q/health/started", func(w http.ResponseWriter, _ *http.Request) {
		httpkit.JSON(w, http.StatusOK, health.Response{Status: health.Up, Checks: []health.CheckResult{}})
	})
	mux.Handle(Prefix+"/q/", http.StripPrefix(Prefix, q))
	mux.Handle(ingress.RegistryTokenPath, ingress.RegistryToken())
	for _, f := range families {
		f.Register(mux, d)
	}
}

// Hidden returns the route patterns the families keep out of the API document.
func Hidden(families []app.Family) []string {
	var out []string
	for _, f := range families {
		out = append(out, f.Hidden...)
	}
	return out
}
