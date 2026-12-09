package engine

import "context"

// Foreign is what a run of the migration (qits-3560) tells the engine about
// the old Java store: the identities that store holds, and how to bring one
// here. It goes away with internal/upstream.
//
// With it, a type's keep rule is asked about the identities of both stores
// at once. So "what the rule keeps" also names what is still only in the old
// store, and that is exactly what the backfill must copy.
type Foreign struct {
	// Candidates are the identities the old store holds, in the type's own
	// spelling, without blobs. An identity that is here too may be in it.
	Candidates []Candidate
	// Labels are the pointers of the old store that name an identity (npm:
	// its dist-tags). Nil when the type has none.
	Labels map[Key][]string
	// Fetch makes one identity of the old store complete here. It does
	// nothing when it is complete already. An adapter calls it before it
	// reads a document of an identity (a pom, a manifest, a go.mod), so a
	// keep closure never reads half a store. An error stops the type's
	// plan: nothing is then known about the type.
	Fetch func(ctx context.Context, key Key) error

	held map[Key]struct{}
}

// Holds reports whether the old store holds the identity.
func (f *Foreign) Holds(key Key) bool {
	if f == nil {
		return false
	}
	if f.held == nil {
		f.held = make(map[Key]struct{}, len(f.Candidates))
		for _, c := range f.Candidates {
			f.held[c.Key()] = struct{}{}
		}
	}
	_, ok := f.held[key]
	return ok
}

// Migrating is an adapter that reads documents of its identities to compute
// its keeps. The engine hands it the Foreign of the run before PinnedBy.
type Migrating interface {
	Migrate(f *Foreign)
}

// Union is the local candidates followed by the foreign ones this store
// does not hold.
func Union(local []Candidate, f *Foreign) []Candidate {
	if f == nil || len(f.Candidates) == 0 {
		return local
	}
	here := make(map[Key]struct{}, len(local))
	for _, c := range local {
		here[c.Key()] = struct{}{}
	}
	out := append([]Candidate{}, local...)
	for _, c := range f.Candidates {
		if _, ok := here[c.Key()]; !ok {
			here[c.Key()] = struct{}{}
			out = append(out, c)
		}
	}
	return out
}
