package npmgc

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
)

// The keep closure: what the kept npm versions need to install
// (NpmKeepClosure; java-surface.md, section 17.3.2).
//
// The walk starts from the seeds (versions kept for a reason of their own)
// and follows two kinds of edge from every version it reaches:
//
//   - the version's manifest: dependencies, peerDependencies and
//     optionalDependencies. A range resolves to the single highest stored
//     version that satisfies it, which is what a fresh install would pick.
//     devDependencies are not read: a consumer never installs them.
//   - the version's SBOM, when one is stored: every pkg:npm/ purl that names
//     a stored version exactly. It names the versions the build locked.
//
// "Internal" means "stored here": a dependency on a package this store does
// not hold is ignored, whatever its spec.
//
// The closure is a keep set, so a partial one would be a deletion. A version
// whose documents cannot be read or resolved is broken: the walk follows
// the edges it did find, keeps every stored version of the package as a
// precaution, walks those too, and goes on (Result.Broken). Only a walk
// past its limit stops with Incomplete, and the caller then keeps every npm
// identity of the run.

const (
	// MaxCoordinatesRead bounds the walk. It guards against a bug, not the
	// rule: the live registry holds a few hundred versions.
	MaxCoordinatesRead = 20_000
	// MaxDocumentBytes is how much of one manifest or SBOM is read (32 MiB).
	MaxDocumentBytes = 32 << 20
)

// The parts of the edge sentences. They are on the wire.
const (
	dependencyOf         = "a dependency of "
	peerDependencyOf     = "a peer dependency of "
	optionalDependencyOf = "an optional dependency of "
	namedBySBOM          = "named by the SBOM of "
	whichIsKept          = ", which is kept"
)

// fields are the manifest fields an install resolves, in Java's order, each
// with the start of its sentence.
var fields = []struct{ name, rule string }{
	{"dependencies", dependencyOf},
	{"peerDependencies", peerDependencyOf},
	{"optionalDependencies", optionalDependencyOf},
}

// Documents reads the documents of stored versions. A coordinate is
// "name@version".
type Documents interface {
	// Manifest returns the version's stored manifest, or nil when it has
	// none. The error is for one that cannot be read.
	Manifest(coordinate string) ([]byte, error)
	// SBOM returns the stored SBOM of the version, or nil when there is none.
	SBOM(coordinate string) ([]byte, error)
	// DistTag returns the version a dist-tag of a stored package names.
	DistTag(packageName, tag string) (version string, ok bool)
}

// Incomplete: the walk could not read Coordinate, for Reason. As the answer
// of Closure: the walk stopped, and nothing it found may be trusted.
type Incomplete struct{ Coordinate, Reason string }

// Result is what a walk that finished found.
type Result struct {
	// Reached maps every stored version an edge reached to the sentence of
	// the first edge that did. A seed is in it only when another version's
	// edge reached it too.
	Reached map[string]string
	// Precaution maps every stored version that only a broken version's
	// package keeps to that rule (engine.KeptAsPrecaution).
	Precaution map[string]string
	// Broken are the versions the walk could not read, in the order found.
	Broken []Incomplete
}

// Closure walks from the seeds. hosted is every "name@version" this store
// holds, in a fixed order (when two stored versions have the same
// precedence, the first one wins, as in Java). gap is not nil when the walk
// passed its limit; the Result is empty then.
func Closure(seeds, hosted []string, documents Documents) (Result, *Incomplete) {
	w := walk{hosted: map[string]struct{}{}, documents: documents, byPackage: map[string][]hostedVersion{}}
	for _, coordinate := range hosted {
		if _, seen := w.hosted[coordinate]; seen {
			continue
		}
		w.hosted[coordinate] = struct{}{}
		text := versionPart(coordinate)
		parsed, ok := parseVersion(text)
		name := packagePart(coordinate)
		w.byPackage[name] = append(w.byPackage[name], hostedVersion{text, parsed, ok})
	}
	return w.run(seeds)
}

// packagePart is the package of "name@version". A scoped name starts with
// "@", so the last "@" is the separator.
func packagePart(coordinate string) string {
	at := strings.LastIndex(coordinate, "@")
	if at <= 0 {
		return coordinate
	}
	return coordinate[:at]
}

// versionPart is the version of "name@version".
func versionPart(coordinate string) string {
	at := strings.LastIndex(coordinate, "@")
	if at <= 0 {
		return ""
	}
	return coordinate[at+1:]
}

type edge struct {
	target, rule string
	// precaution: no reference, it keeps the package of a broken version.
	precaution bool
}

type hostedVersion struct {
	text   string
	parsed version
	semver bool
}

type walk struct {
	hosted    map[string]struct{}
	documents Documents
	byPackage map[string][]hostedVersion
}

func (w *walk) run(seeds []string) (Result, *Incomplete) {
	reached, precaution := map[string]string{}, map[string]string{}
	var broken []Incomplete
	visited := map[string]struct{}{}
	var pending []string
	// Sorted, so two runs over one store walk in one order and name the same
	// first referrer.
	sorted := append([]string(nil), seeds...)
	sort.Slice(sorted, func(i, j int) bool { return javaCompare(sorted[i], sorted[j]) < 0 })
	for _, seed := range sorted {
		if _, in := w.hosted[seed]; !in {
			continue
		}
		if _, seen := visited[seed]; !seen {
			visited[seed] = struct{}{}
			pending = append(pending, seed)
		}
	}
	for read := 0; len(pending) > 0; {
		if read++; read > MaxCoordinatesRead {
			return Result{}, &Incomplete{pending[0], "the walk passed " + strconv.Itoa(MaxCoordinatesRead) + " versions"}
		}
		referrer := pending[0]
		pending = pending[1:]
		// On a break, the edges found before it still count.
		edges, gap := w.edgesOf(referrer)
		if gap != nil {
			broken = append(broken, *gap)
			name := packagePart(referrer)
			for _, v := range w.byPackage[name] {
				edges = append(edges, edge{name + "@" + v.text, engine.KeptAsPrecaution(referrer, name), true})
			}
		}
		for _, e := range edges {
			if _, in := w.hosted[e.target]; !in || e.target == referrer {
				continue
			}
			kept := reached
			if e.precaution {
				kept = precaution
			}
			if _, had := kept[e.target]; !had {
				kept[e.target] = e.rule
			}
			if _, seen := visited[e.target]; !seen {
				visited[e.target] = struct{}{}
				pending = append(pending, e.target)
			}
		}
	}
	for coordinate := range reached {
		delete(precaution, coordinate)
	}
	return Result{Reached: reached, Precaution: precaution, Broken: broken}, nil
}

func (w *walk) edgesOf(coordinate string) ([]edge, *Incomplete) {
	var edges []edge
	gap := func(reason string) ([]edge, *Incomplete) { return edges, &Incomplete{coordinate, reason} }

	manifestBytes, err := w.documents.Manifest(coordinate)
	if err != nil {
		return gap("its manifest could not be read (" + bounded(err.Error()) + ")")
	}
	if manifestBytes == nil {
		return gap("it has no manifest in this store, so its dependencies are unknown")
	}
	manifest, err := parseJSON(manifestBytes)
	if err != nil || manifest.kind != kindObject {
		return gap("its manifest does not parse as a JSON object")
	}
	for _, field := range fields {
		declared := manifest.get(field.name)
		if declared == nil || declared.kind == kindNull {
			continue
		}
		if declared.kind != kindObject {
			return gap("its manifest's " + field.name + " is not an object")
		}
		for _, name := range declared.keys {
			target, reason, stored := w.resolve(field.name, name, declared.members[name])
			if reason != "" {
				// Which version it installs is unknown: keep every stored
				// version of the package it names.
				for _, v := range w.byPackage[stored] {
					edges = append(edges, edge{stored + "@" + v.text, engine.KeptAsPrecaution(coordinate, stored), true})
				}
				return gap(reason)
			}
			if target != "" {
				edges = append(edges, edge{target: target, rule: field.rule + coordinate + whichIsKept})
			}
		}
	}

	sbomBytes, err := w.documents.SBOM(coordinate)
	if err != nil {
		return gap("its SBOM could not be read (" + bounded(err.Error()) + ")")
	}
	if sbomBytes != nil {
		components, err := sbomComponents(sbomBytes)
		if err != nil {
			return gap("its SBOM does not parse as CycloneDX JSON (" + bounded(err.Error()) + ")")
		}
		for _, component := range components {
			edges = append(edges, edge{target: component, rule: namedBySBOM + coordinate + whichIsKept})
		}
	}
	return edges, nil
}

// tagName is what a dist-tag name may look like: not a range, not a URL,
// not a path.
var tagName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9._-]*$`)

// resolve returns the stored version one manifest entry resolves to, or ""
// when it names nothing stored here. reason is set (the version is broken)
// when the entry is on a stored package and its spec cannot be read;
// storedPackage is then that package.
func (w *walk) resolve(field, name string, value *node) (target, reason, storedPackage string) {
	packageName := name
	spec, text := "", value != nil && value.kind == kindString
	if text {
		spec = javaTrim(value.text)
	}
	if text && strings.HasPrefix(spec, "npm:") {
		// An alias installs another package under this name: the target is
		// what is downloaded.
		aliased := spec[len("npm:"):]
		if at := strings.LastIndex(aliased, "@"); at > 0 {
			packageName = aliased[:at]
			spec = javaTrim(aliased[at+1:])
		} else {
			packageName = aliased
			spec = ""
		}
	}
	versions, stored := w.byPackage[packageName]
	if !stored {
		return "", "", ""
	}
	if !text {
		return "", "its " + field + " entry for " + packageName + " is not a string", packageName
	}
	if _, exact := w.hosted[packageName+"@"+spec]; exact {
		return packageName + "@" + spec, "", ""
	}
	r, err := ParseRange(spec)
	if err != nil {
		if tagName.MatchString(spec) {
			if tagged, ok := w.documents.DistTag(packageName, spec); ok {
				return packageName + "@" + tagged, "", ""
			}
		}
		return "", "its " + field + " entry " + packageName + "@" + bounded(spec) + " is not a range or dist-tag this rule can resolve", packageName
	}
	var best *hostedVersion
	for i := range versions {
		candidate := &versions[i]
		if candidate.semver && r.test(candidate.parsed) && (best == nil || candidate.parsed.compare(best.parsed) > 0) {
			best = candidate
		}
	}
	if best == nil {
		return "", "", ""
	}
	return packageName + "@" + best.text, "", ""
}

// bounded cuts a text to 200 characters (UTF-16 units, as Java counts them).
func bounded(text string) string {
	if len(text) <= 200 {
		return text
	}
	units := utf16.Encode([]rune(text))
	if len(units) <= 200 {
		return text
	}
	return string(utf16.Decode(units[:200])) + "…"
}

// --- the SBOM ---

// errNotObject has Java's text: the reason sentence quotes it.
var errNotObject = errors.New("java.lang.IllegalArgumentException: not a JSON object")

// sbomComponents returns every npm coordinate that the components of a
// CycloneDX JSON document name by purl, nested components too, as
// "name@version", in document order and each once. A component with another
// purl type, or with no purl, names nothing.
func sbomComponents(document []byte) ([]string, error) {
	root, err := parseJSON(document)
	if errors.Is(err, io.EOF) {
		return nil, errNotObject // an empty document: Java reads it as "no value"
	}
	if err != nil {
		return nil, err
	}
	if root.kind != kindObject {
		return nil, errNotObject
	}
	var found []string
	seen := map[string]struct{}{}
	var collect func(components *node)
	collect = func(components *node) {
		if components == nil || components.kind != kindArray {
			return
		}
		for _, component := range components.items {
			if component.kind != kindObject {
				continue
			}
			if purl := component.get("purl"); purl != nil && purl.kind == kindString {
				if coordinate := fromPurl(javaTrim(purl.text)); coordinate != "" {
					if _, had := seen[coordinate]; !had {
						seen[coordinate] = struct{}{}
						found = append(found, coordinate)
					}
				}
			}
			collect(component.get("components"))
		}
	}
	collect(root.get("components"))
	return found, nil
}

// fromPurl reads "pkg:npm/[<namespace>/]<name>@<version>[?...][#...]" as
// "[@scope/]name@version", or "" for anything else. The "@" of a scope is
// "%40" by the purl rules and bare from some tools; both read the same.
func fromPurl(purl string) string {
	rest, ok := strings.CutPrefix(purl, "pkg:npm/")
	if !ok {
		return ""
	}
	if cut := strings.IndexAny(rest, "?#"); cut >= 0 {
		rest = rest[:cut]
	}
	at := strings.LastIndex(rest, "@")
	if at <= 0 {
		return ""
	}
	name := percentDecoded(rest[:at])
	version := percentDecoded(rest[at+1:])
	if isBlank(name) || isBlank(version) || strings.HasPrefix(name, "/") || strings.HasSuffix(name, "/") {
		return ""
	}
	return name + "@" + version
}

// percentDecoded decodes %XX as a purl writes it. A "+" stays a "+". A "%"
// with fewer than two characters after it, or not followed by two hex
// digits, stays as it is.
func percentDecoded(text string) string {
	if !strings.Contains(text, "%") {
		return text
	}
	out := make([]byte, 0, len(text))
	for i := 0; i < len(text); i++ {
		if text[i] == '%' && i+2 < len(text) {
			high, low := hexDigit(text[i+1]), hexDigit(text[i+2])
			if high >= 0 && low >= 0 {
				out = append(out, byte(high*16+low))
				i += 2
				continue
			}
		}
		out = append(out, text[i])
	}
	return strings.ToValidUTF8(string(out), "�")
}

func hexDigit(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10
	}
	return -1
}

// isBlank is String.isBlank: empty, or only Java white space.
func isBlank(s string) bool {
	for _, r := range s {
		white := r == ' ' || (r >= '\t' && r <= '\r') || (r >= 0x1C && r <= 0x1F) ||
			(unicode.In(r, unicode.Zs, unicode.Zl, unicode.Zp) && r != 0xA0 && r != 0x2007 && r != 0x202F)
		if !white {
			return false
		}
	}
	return true
}

// --- JSON ---

// node is one JSON value. An object keeps the order of its keys: the walk
// follows the entries in document order, so a report names the same first
// referrer and the same first gap as the Java service.
type node struct {
	kind    byte
	text    string           // of a string
	keys    []string         // of an object: each key once, in the order of first sight
	members map[string]*node // of an object: the last value of a repeated key wins
	items   []*node          // of an array
}

const (
	kindObject = 'o'
	kindArray  = 'a'
	kindString = 's'
	kindNull   = 'n'
	kindOther  = 'x' // a number or a boolean
)

func (n *node) get(key string) *node {
	if n == nil || n.kind != kindObject {
		return nil
	}
	return n.members[key]
}

var errNotUTF8 = errors.New("invalid UTF-8")

// parseJSON reads the first JSON value of data. What follows it is not
// read, as in the Java service's parser. An empty document is io.EOF.
func parseJSON(data []byte) (*node, error) {
	if !utf8.Valid(data) {
		return nil, errNotUTF8 // Java refuses it; so the document is a gap
	}
	// Decode checks the whole first value. The token reader below then only
	// sees a value that is known to be well formed.
	var first json.RawMessage
	if err := json.NewDecoder(bytes.NewReader(data)).Decode(&first); err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(first))
	dec.UseNumber()
	return readNode(dec)
}

func readNode(dec *json.Decoder) (*node, error) {
	token, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch t := token.(type) {
	case string:
		return &node{kind: kindString, text: t}, nil
	case nil:
		return &node{kind: kindNull}, nil
	case json.Delim:
		switch t {
		case '{':
			n := &node{kind: kindObject, members: map[string]*node{}}
			for dec.More() {
				keyToken, err := dec.Token()
				if err != nil {
					return nil, err
				}
				key, ok := keyToken.(string)
				if !ok {
					return nil, errors.New("an object key is not a string")
				}
				value, err := readNode(dec)
				if err != nil {
					return nil, err
				}
				if _, had := n.members[key]; !had {
					n.keys = append(n.keys, key)
				}
				n.members[key] = value
			}
			_, err := dec.Token() // the closing brace
			return n, err
		case '[':
			n := &node{kind: kindArray}
			for dec.More() {
				item, err := readNode(dec)
				if err != nil {
					return nil, err
				}
				n.items = append(n.items, item)
			}
			_, err := dec.Token() // the closing bracket
			return n, err
		}
	}
	return &node{kind: kindOther}, nil
}
