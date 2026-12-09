package gc

import "qits.wohlben.eu/qits-artifacts-goservice/internal/app"

// THE MIGRATION RULE, in this one place (owner decision, qits-3560). It goes
// away with internal/upstream.
//
// While the old Java service is configured as the upstream, this service
// deletes nothing: a sweep answers "aborted", and a plan says
// executable:false with this reason but still reports what it would do.
//
// Why: a local copy that a sweep deletes comes back from the old service on
// the next read; an npm tombstone would hide a version the old service still
// serves; and the pins must also cover artifacts that only the old service
// holds, which this service cannot see.
func migrationBlock(d *app.Deps) string {
	if d.Upstream.Enabled() {
		return "this store is still being copied from the old artifacts service (QITS_ARTIFACTS_JAVA_ORIGIN is set), so nothing is deleted here: a deleted copy would come back from the old service on the next read"
	}
	return ""
}
