package npmgc

import (
	"fmt"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
)

// This file is for the migration (qits-3560); it goes away with
// internal/upstream. In a run of the backfill or of the pin check the keep
// closure also walks versions that the old Java store holds. Before it
// reads a document of such a version, the version is copied here
// (engine.Foreign.Fetch).

// Migrate takes the old store's identities for this run (engine.Migrating).
func (a *Adapter) Migrate(f *engine.Foreign) { a.foreign = f }

// foreignTags adds the dist-tags of the old store (engine.Foreign.Labels)
// to the two tag tables of PinnedBy. A tag this store has already wins.
func (a *Adapter) foreignTags(candidates []engine.Candidate, tagged map[string]string, tagsByPackage map[string]map[string]string) {
	if a.foreign == nil {
		return
	}
	for _, c := range candidates {
		for _, tag := range a.foreign.Labels[c.Key()] {
			name, version := packagePart(c.Identity), versionPart(c.Identity)
			byTag := tagsByPackage[name]
			if byTag == nil {
				byTag = map[string]string{}
				tagsByPackage[name] = byTag
			}
			if _, had := byTag[tag]; had {
				continue
			}
			byTag[tag] = version
			if _, had := tagged[c.Group+"@"+version]; !had {
				tagged[c.Group+"@"+version] = tag
			}
		}
	}
}

// migration is the state of one run's fetches.
type migration struct {
	foreign *engine.Foreign
	done    map[string]bool
	err     error
}

func (m *migration) failed() error {
	if m == nil {
		return nil
	}
	return m.err
}

// complete copies a version of the old store here before its first
// document is read.
func (s *storeDocuments) complete(coordinate string) error {
	m := s.migration
	if m == nil {
		return nil
	}
	if m.err != nil {
		return m.err
	}
	key := engine.Key{Repository: s.repositoryOf[coordinate], Identity: coordinate}
	if m.done[coordinate] || !m.foreign.Holds(key) {
		return nil
	}
	m.done[coordinate] = true
	err := m.foreign.Fetch(s.ctx, key)
	if err == nil {
		// Its SBOM may have come with it.
		err = s.loadSBOMs()
	}
	if err != nil {
		m.err = fmt.Errorf("the keep closure of npm stops at %s, which the old store holds: %w", coordinate, err)
	}
	return m.err
}
