package gc

import (
	"context"
	"fmt"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
)

// THE MIGRATION RULE, in this one place (owner decision, qits-3560). It goes
// away with internal/upstream.
//
// While the old Java service is configured as the upstream:
//
//   - The application purge refuses, and the inventory is not complete
//     (both ask MigrationBlock).
//   - A sweep deletes only what the old store does not hold (heldByOldStore).
//     A deleted copy of an identity the old store holds would come back on
//     the next read, and an npm tombstone would hide a version it still
//     serves. So per type, the sweep reads the old store's census and keeps
//     every dead identity the census names. A census that fails keeps the
//     whole type.
//   - Maven, npm, Go and SBOMs delete nothing (closureTypes): their keeps
//     cross identities (a parent POM, a dependency, a required module, the
//     artifact of an SBOM), and a kept identity only the old store holds may
//     need one that only this store holds. This store cannot read that
//     closure without copying.
//
// The switch is QITS_ARTIFACTS_JAVA_ORIGIN=off. Set it only after the pin
// check (internal/backfill) lists nothing.

// MigrationBlock is why the purge deletes nothing now, or "" when it may.
func MigrationBlock(d *app.Deps) string {
	if d.Upstream.Enabled() {
		return "this store is still being copied from the old artifacts service (the upstream is on; QITS_ARTIFACTS_JAVA_ORIGIN=off ends it), so nothing is deleted here: a deleted copy would come back from the old service on the next read"
	}
	return ""
}

// The rules of a dead identity a sweep keeps while the upstream is on.
const (
	heldByOldStore = "held by the old store; released by /migration/release first"
	closureWaits   = "kept while the old store is on: the keeps of this type cross identities, and a kept identity only the old store holds may need this one; collected once the upstream is off"
)

// closureTypes delete nothing while the upstream is on.
var closureTypes = map[string]bool{
	repositories.MavenPackages.Key: true,
	repositories.NPMPackages.Key:   true,
	repositories.GoModules.Key:     true,
	repositories.SBOMs.Key:         true,
}

// migrating applies the migration rule to one type's plan. It returns the
// plan to apply; err is why the type must delete nothing in this run.
func (r *run) migrating(ctx context.Context, t repositories.Type, plan engine.Plan) (engine.Plan, error) {
	if !r.g.d.Upstream.Enabled() || len(plan.Dead) == 0 {
		return plan, nil
	}
	if closureTypes[t.Key] {
		return spare(plan, func(engine.Dead) string { return closureWaits }), nil
	}
	held, err := r.census(ctx, t)
	if err != nil {
		return engine.Plan{}, err
	}
	return spare(plan, func(d engine.Dead) string {
		if _, ok := held[engine.Key{Repository: d.Repository, Identity: d.Identity.Identity}]; ok {
			return heldByOldStore
		}
		return ""
	}), nil
}

// census reads every identity the old store holds of a type. An answer that
// is not whole is an error: the caller then deletes nothing of the type.
func (r *run) census(ctx context.Context, t repositories.Type) (map[engine.Key]struct{}, error) {
	wire := t.Wire()
	held := map[engine.Key]struct{}{}
	seen := map[string]bool{}
	cursor := ""
	for {
		page, err := r.g.d.Upstream.Census(ctx, wire, cursor)
		if err != nil {
			return nil, fmt.Errorf("the old store's census of %s could not be read, so nothing of it is deleted in this run: %w", wire, err)
		}
		for _, it := range page.Items {
			if it.Type != wire {
				return nil, fmt.Errorf("the old store's census of %s lists an item of %q, so nothing of it is deleted in this run", wire, it.Type)
			}
			held[engine.Key{Repository: it.Repository, Identity: it.Identity}] = struct{}{}
		}
		if page.NextCursor == nil || *page.NextCursor == "" {
			return held, nil
		}
		if seen[*page.NextCursor] {
			return nil, fmt.Errorf("the old store's census of %s is not whole, so nothing of it is deleted in this run: %w", wire, upstream.ErrCursorLoop)
		}
		seen[*page.NextCursor] = true
		cursor = *page.NextCursor
	}
}

// spare moves each dead identity that rule names to the kept ones, with
// that rule, and keeps its blobs.
func spare(plan engine.Plan, rule func(engine.Dead) string) engine.Plan {
	out := engine.Plan{Dead: []engine.Dead{}, Kept: append([]engine.Identity{}, plan.Kept...),
		Retained: make(map[string]struct{}, len(plan.Retained)), Warnings: plan.Warnings}
	for k := range plan.Retained {
		out.Retained[k] = struct{}{}
	}
	moved := false
	for _, d := range plan.Dead {
		why := rule(d)
		if why == "" {
			out.Dead = append(out.Dead, d)
			continue
		}
		moved = true
		out.Kept = append(out.Kept, engine.Identity{Repository: d.Repository, Identity: d.Identity.Identity, Rule: why})
		for _, b := range d.Blobs {
			out.Retained[b.Key] = struct{}{}
		}
	}
	if moved {
		engine.SortIdentities(out.Kept)
	}
	return out
}
