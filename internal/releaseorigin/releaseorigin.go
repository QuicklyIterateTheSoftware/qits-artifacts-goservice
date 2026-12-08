// Package releaseorigin keeps which release produced which artifact: one
// durable event listener that fills the table, and one read route
// (java-surface.md, 15.6 and 15.7).
//
// STUB: the route answers 501 and the listener consumes nothing yet. The
// owner of this family writes Handle and the route; the wiring is done: main
// runs every listener a family returns on the service's event bus.
package releaseorigin

import (
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-eventstream-golib"
)

// ConsumerID keys the listener's claims and watermark in the eventstream
// database. It is storage: never rename it. It is the Java listener's id, so
// the meaning stays the same; the Go service has its own eventstream
// database, so it starts from its own watermark.
const ConsumerID = "artifacts-release-origins"

// Family is this package's entry in internal/families.
func Family() app.Family {
	return app.Family{Name: "releaseorigin", Register: Register, Listeners: Listeners}
}

// Register registers the read route.
func Register(mux app.Mux, d *app.Deps) {
	mux.Handle("GET /artifacts/api/release-origins", d.Read(httpkit.NotImplemented("releaseorigin")))
}

// Listeners returns the family's durable listeners. STUB: none yet. Return
// one eventstream.Listener{ConsumerID: ConsumerID, Names: ..., Handle: ...}
// here; delivery is at least once, so Handle must be idempotent.
func Listeners(d *app.Deps) []eventstream.Listener { return nil }
