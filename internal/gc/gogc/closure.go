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
// (a pinned digest, the newest two releases of a module). When the closure
// cannot be completed, every Go identity is kept that run. The walk still
// goes on past a broken version, so every broken version it reaches is
// named.
package gogc

import (
	"errors"
	"strings"
	"unicode/utf8"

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

// Incomplete says which version the walk could not read, and why. The
// adapter then keeps every Go identity: a partial closure is never a
// deletion.
type Incomplete struct{ Identity, Reason string }

// The reasons of an incomplete walk. They are on the wire, in the rule
// sentence of every kept identity.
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
// broken lists, in the order found, every walked version whose go.mod is
// missing, cannot be read or does not parse. The walk follows nothing from
// such a version and goes on; reached is then partial.
func From(seeds, hosted []string, documents Documents) (reached map[string]string, broken []Incomplete) {
	isHosted, isSeed := setOf(hosted), setOf(seeds)
	reached = map[string]string{}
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
		requires, reason := read(documents, identity)
		if reason != "" {
			broken = append(broken, Incomplete{identity, reason})
			continue
		}
		for _, r := range requires {
			needed := r.Module + "@" + r.Version
			if !isHosted[needed] || visited[needed] {
				continue
			}
			visited[needed] = true
			if !isSeed[needed] {
				reached[needed] = Edge(identity)
			}
			queue = append(queue, needed)
		}
	}
	return reached, broken
}

// read reads the requirements of one version; reason says why it could not.
func read(documents Documents, identity string) (requires []gomod.Coordinate, reason string) {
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

// Probe answers why one stored version that the walk did not reach is
// broken, or "" when it is not. A go.mod that is not stored is absent, not
// broken: nothing reads through a version nothing keeps.
func Probe(documents Documents, identity string) string {
	if _, reason := read(documents, identity); reason != reasonNoGoMod {
		return reason
	}
	return ""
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
