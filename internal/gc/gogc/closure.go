// Package gogc is the garbage collection of the hosted Go modules
// (java-surface.md, 17.2.4 and 17.3.3): the adapter of the type
// "go-modules" and its keep closure.
//
// One identity is one module version, "<module>@<version>", with all of its
// files (.info, .mod, .zip). A version is collected whole.
//
// Kept, in this order: a version a go.mod on some repository's main
// requires (the maintenance pins); everything the go.mod requirements of the
// kept versions reach (the closure, in this file); then the engine's rules
// (a pinned digest, the newest two releases of a module). A kept version
// whose go.mod is missing, unreadable or does not parse is broken: every
// stored version of its module is kept as a precaution, the rest is
// collected as usual, and the report has a warning for it.
package gogc

import (
	"errors"
	"strings"
	"unicode/utf8"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gomod"
)

// MaxGoModBytes is the largest go.mod the closure reads. It is Go's own
// limit for a go.mod.
const MaxGoModBytes = 16 << 20

// Documents is how the walk reads the go.mod of a version.
type Documents interface {
	// Mod returns the go.mod of "<module>@<version>". found is false when
	// the version has no stored go.mod.
	Mod(identity string) (mod []byte, found bool, err error)
}

// DocumentsFunc makes a function a Documents.
type DocumentsFunc func(identity string) ([]byte, bool, error)

// Mod calls the function.
func (f DocumentsFunc) Mod(identity string) ([]byte, bool, error) { return f(identity) }

// Incomplete says which version the walk could not read, and why.
type Incomplete struct{ Identity, Reason string }

// Result is what the walk found.
type Result struct {
	// Reached maps every hosted identity a go.mod requires to the sentence
	// that keeps it. A seed is never in it.
	Reached map[string]string
	// Precaution maps every hosted identity that only a broken version's
	// module keeps to that rule (engine.KeptAsPrecaution).
	Precaution map[string]string
	// Broken are the versions whose go.mod could not be read, in the order
	// found.
	Broken []Incomplete
}

// The reasons of a broken version. They are on the wire, in its warning.
const (
	reasonNoGoMod    = "it has no stored go.mod"
	reasonUnreadable = "its go.mod could not be read: "
	reasonNoParse    = "its go.mod does not parse: "
)

// Edge is the rule sentence of an identity that the go.mod of a kept
// identity requires.
func Edge(requiredBy string) string {
	return "required by the go.mod of " + requiredBy + ", which is kept"
}

// From walks from the seeds over the hosted identities. It returns every
// hosted identity that the walk reached, with the sentence that keeps it. A
// seed is never in the answer: a seed is kept by its own rule.
//
// The walk keeps everything that is required. It selects no version: every
// "require <module> <version>" whose exact version is hosted is kept, and
// its own go.mod is read too, because Go's version selection reads the
// go.mod of every version in the graph. Indirect requirements count. A
// required version that is not hosted is not a gap: there is nothing to keep.
//
// A go.mod that is missing, cannot be read or does not parse makes its
// version broken: every hosted version of its module is then walked, kept
// as a precaution.
func From(seeds, hosted []string, documents Documents) Result {
	isHosted, isSeed := setOf(hosted), setOf(seeds)
	byModule := map[string][]string{}
	for _, identity := range hosted {
		module := moduleOf(identity)
		byModule[module] = append(byModule[module], identity)
	}
	out := Result{Reached: map[string]string{}, Precaution: map[string]string{}}
	visited := map[string]bool{}
	var queue []string
	for _, seed := range seeds {
		if isHosted[seed] && !visited[seed] {
			visited[seed] = true
			queue = append(queue, seed)
		}
	}
	for len(queue) > 0 {
		identity := queue[0]
		queue = queue[1:]
		requires, broken := read(documents, identity)
		if broken != "" {
			out.Broken = append(out.Broken, Incomplete{identity, broken})
			module := moduleOf(identity)
			for _, sibling := range byModule[module] {
				if visited[sibling] {
					continue
				}
				visited[sibling] = true
				if !isSeed[sibling] {
					out.Precaution[sibling] = engine.KeptAsPrecaution(identity, module)
				}
				queue = append(queue, sibling)
			}
			continue
		}
		for _, r := range requires {
			needed := r.Module + "@" + r.Version
			if !isHosted[needed] {
				continue
			}
			if !isSeed[needed] {
				// The first edge names it; an edge outranks a precaution.
				_, byEdge := out.Reached[needed]
				_, byPrecaution := out.Precaution[needed]
				if !byEdge && (byPrecaution || !visited[needed]) {
					delete(out.Precaution, needed)
					out.Reached[needed] = Edge(identity)
				}
			}
			if !visited[needed] {
				visited[needed] = true
				queue = append(queue, needed)
			}
		}
	}
	return out
}

// read reads the requirements of one version; broken is why it could not.
func read(documents Documents, identity string) (requires []gomod.Coordinate, broken string) {
	mod, found, err := documents.Mod(identity)
	if err != nil {
		return nil, reasonUnreadable + err.Error()
	}
	if !found {
		return nil, reasonNoGoMod
	}
	requires, err = Requires(mod)
	if err != nil {
		return nil, reasonNoParse + err.Error()
	}
	return requires, ""
}

// moduleOf is the module path of "<module>@<version>".
func moduleOf(identity string) string {
	if i := strings.LastIndex(identity, "@"); i >= 0 {
		return identity[:i]
	}
	return identity
}

// Requires returns every requirement of a go.mod, direct and indirect.
//
// Two readers must both accept the file: the port of the Java service's
// reader (lexer.go) and the Go family's gomod.ParseRequirements, which uses
// Go's own golang.org/x/mod/modfile. Each of them is strict, and they are
// not the same: the Java reader knows less of the format, modfile checks
// more (the go directive, one module line, the major version of a path).
// When one of them refuses, the file is refused and the whole type is kept
// that run. The answer is what either of them read, so a requirement that
// only one reader sees still keeps its version.
func Requires(goMod []byte) ([]gomod.Coordinate, error) {
	byJava, err := javaRequires(strings.ToValidUTF8(string(goMod), string(utf8.RuneError)))
	if err != nil {
		return nil, err
	}
	byGo, err := gomod.ParseRequirements(goMod)
	if err != nil {
		// The family's error starts with the reason sentence; the walk adds
		// that itself, so only the detail is kept.
		detail := strings.TrimPrefix(err.Error(), gomod.ErrGoModInvalid.Error()+": ")
		return nil, errors.New(detail)
	}
	seen := map[gomod.Coordinate]bool{}
	var all []gomod.Coordinate
	for _, list := range [][]gomod.Coordinate{byJava, byGo} {
		for _, r := range list {
			if !seen[r] {
				seen[r] = true
				all = append(all, r)
			}
		}
	}
	return all, nil
}

func setOf(values []string) map[string]bool {
	set := make(map[string]bool, len(values))
	for _, v := range values {
		set[v] = true
	}
	return set
}
