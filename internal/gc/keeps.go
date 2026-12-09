package gc

import (
	"context"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/pins"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
)

// This file is for the migration (qits-3560): the backfill and the pin
// check ask the GC what a sweep would keep. It is the same computation as a
// plan (own.planWith), so there is one keep rule and one keep closure.

// TypeKeeps is what one repository type keeps.
type TypeKeeps struct {
	Type repositories.Type
	// KeepsAll: the type never deletes (the three CI types). Kept is empty.
	KeepsAll bool
	// Error is why the type could not be judged; "" when it was.
	Error string
	// Kept are the kept identities with their rule: those of this store,
	// and, with a Foreign, those that are still only in the old store.
	Kept []engine.Identity
	// Local are this store's identities by key, with their files.
	Local map[engine.Key]engine.Candidate
}

// Keeps is the answer of GC.Keeps.
type Keeps struct {
	// PinFailures has one sentence per pin source that did not answer. With
	// any, no type was judged.
	PinFailures []string
	Pins        *pins.Pins
	// Types are the ten types in report order.
	Types []TypeKeeps
}

// ReadPins reads the pins of a run as a plan does: from the supplied
// documents, or from the five sources.
func (g *GC) ReadPins(ctx context.Context, supplied *pins.Supplied) *pins.Pins {
	return g.read(ctx, g.current(), supplied)
}

// GoModulePrefix is the prefix of the platform's own Go modules.
func (g *GC) GoModulePrefix() string { return g.current().GoModulePrefix }

// Keeps computes what a sweep run now would keep, for every type, under the
// pins p. foreign gives, by type key, the identities the old store holds;
// they are judged together with the local ones. It changes nothing by
// itself; a Foreign.Fetch may copy.
func (g *GC) Keeps(ctx context.Context, p *pins.Pins, foreign map[string]*engine.Foreign) (Keeps, error) {
	r := g.newRun()
	out := Keeps{PinFailures: p.Failures, Pins: p}
	if !p.Complete() {
		return out, nil
	}
	claiming := claimants(r.strategies)
	for _, t := range registeredTypes() {
		line := TypeKeeps{Type: t, Local: map[engine.Key]engine.Candidate{}}
		switch claimed := claiming[t.Key]; {
		case len(claimed) != 1:
			line.Error = "no single strategy is registered for " + t.Wire()
		default:
			switch st := claimed[0].(type) {
			case keepAll:
				line.KeepsAll = true
			case own:
				plan, local, err := st.planWith(ctx, p, foreign[t.Key])
				if err != nil {
					if ctx.Err() != nil {
						return out, ctx.Err()
					}
					line.Error = message(err)
					break
				}
				line.Kept = plan.Kept
				for _, c := range local {
					line.Local[c.Key()] = c
				}
			default:
				line.Error = "the strategy of " + t.Wire() + " cannot say what it keeps"
			}
		}
		out.Types = append(out.Types, line)
	}
	return out, nil
}
