package mavengc

import (
	"fmt"
	"strings"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/maven"
)

// This file is for the migration (qits-3560); it goes away with
// internal/upstream. In a run of the backfill or of the pin check the keep
// closure also walks coordinates that the old Java store holds. Before it
// reads a document of such a coordinate, the coordinate is made complete
// here (engine.Foreign.Fetch): the closure never reads half a store.

// Migrate takes the old store's identities for this run (engine.Migrating).
func (a *Adapter) Migrate(f *engine.Foreign) { a.foreign = f }

// Shell is one identity of the old store: the candidate as Enumerate would
// name it, with no blobs, and the paths of its files.
type Shell struct {
	Candidate engine.Candidate
	Paths     []string
}

// Shells folds the files at paths into identities, as Enumerate does.
// paths are inside one repository: <group path>/<artifact>/<version>/<file>.
func Shells(repository string, paths []string) ([]Shell, error) {
	files := make([]maven.File, 0, len(paths))
	for _, path := range paths {
		files = append(files, maven.File{Repository: repository, Path: path, Name: path[strings.LastIndexByte(path, '/')+1:]})
	}
	units, err := fold(repository, files)
	if err != nil {
		return nil, err
	}
	out := make([]Shell, 0, len(units))
	for _, u := range units {
		c := u.candidate()
		c.Blobs = nil
		out = append(out, Shell{Candidate: c, Paths: u.paths()})
	}
	return out, nil
}

// migration is the state of one run's fetches.
type migration struct {
	foreign *engine.Foreign
	// repositoryOf is the repository of each coordinate of the run.
	repositoryOf map[string]string
	done         map[string]bool
	err          error
}

func (a *Adapter) migrationOf(candidates []engine.Candidate) *migration {
	if a.foreign == nil || a.foreign.Fetch == nil {
		return nil
	}
	m := &migration{foreign: a.foreign, repositoryOf: map[string]string{}, done: map[string]bool{}}
	for _, c := range candidates {
		if _, has := m.repositoryOf[c.Identity]; !has {
			m.repositoryOf[c.Identity] = c.Repository
		}
	}
	return m
}

func (m *migration) failed() error {
	if m == nil {
		return nil
	}
	return m.err
}

// complete makes a coordinate of the old store complete here before its
// first document is read, and then reads where its files are.
func (s *storeDocuments) complete(coordinate string) error {
	m := s.migration
	if m == nil {
		return nil
	}
	if m.err != nil {
		return m.err
	}
	repository, known := m.repositoryOf[coordinate]
	key := engine.Key{Repository: repository, Identity: coordinate}
	if !known || m.done[coordinate] || !m.foreign.Holds(key) {
		return nil
	}
	m.done[coordinate] = true
	if err := m.foreign.Fetch(s.ctx, key); err != nil {
		m.err = fmt.Errorf("the keep closure of maven stops at %s, which the old store holds: %w", coordinate, err)
		return m.err
	}
	// What is here now: the files of the artifact, folded as Enumerate does.
	parts := strings.Split(coordinate, ":")
	if len(parts) != 3 {
		return nil
	}
	files, err := maven.ListArtifactFiles(s.ctx, s.d.DB, repository, parts[0], parts[1])
	if err == nil {
		var units []*unit
		if units, err = fold(repository, files); err == nil {
			for _, u := range units {
				if u.identity == coordinate {
					delete(s.poms, coordinate)
					delete(s.jars, coordinate)
					s.index(u)
				}
			}
			// Its SBOM may have come with it.
			err = s.loadSBOMs()
		}
	}
	if err != nil {
		m.err = err
	}
	return err
}
