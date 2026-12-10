package mavengc

import (
	"sort"
	"strconv"
	"strings"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
)

// The keep closure (MavenKeepClosure; java-surface.md, section 17.3.1).
//
// The walk starts at the seeds (the pins, the newest releases, the newest
// snapshot sets). For each coordinate it reaches that this store holds, it
// follows:
//
//   - every coordinate the coordinate's SBOM names;
//   - the deployment artifact that the Quarkus extension descriptor in its
//     main jar names;
//   - its parent pom and the BOMs its own pom imports;
//   - its non-test pom dependencies, only when it has no SBOM.
//
// A reference to something this store does not hold is ignored. A
// coordinate whose documents the walk cannot read, or whose references it
// cannot resolve, is broken: the walk follows the edges it did find, keeps
// every stored version of the broken artifact (and of the one it stopped
// at) as a precaution, walks those too, and goes on. Closed.Broken lists
// each. A pom whose bytes are not XML is a dead end, not broken: Maven
// cannot resolve through it, so the walk follows nothing from it.
//
// This file has no database in it. It reads documents through Documents.

// The limits of one walk.
const (
	// MaxCoordinatesRead stops a walk that does not end. It is a limit on a
	// bug, not on the rule.
	MaxCoordinatesRead = 20000
	// MaxChainDepth is how deep a parent chain or a chain of imported BOMs
	// may go.
	MaxChainDepth = 32
	// MaxDocumentBytes is how much of one pom, SBOM or descriptor is read.
	MaxDocumentBytes = 32 << 20
)

// The rule sentences of the edges. They are on the wire.
const (
	NamedBySBOM    = "named by the SBOM of "
	ParentOf       = "parent pom of "
	ImportedBy     = "BOM imported by the pom of "
	DependencyOf   = "dependency in the pom of "
	WhichHasNoSBOM = " (which has no SBOM)"
	DeploymentOf   = "deployment artifact the Quarkus extension descriptor names in the jar of "
	// NotXML is what a dead end's line adds to the rule that keeps it.
	NotXML = "pom is not XML — maven cannot resolve through it, so the closure follows nothing from it"
)

// ExtensionDescriptor is where the runtime jar of a Quarkus extension names
// its deployment artifact.
const ExtensionDescriptor = "META-INF/quarkus-extension.properties"

// Documents reads the documents of one stored coordinate. found is false
// when the coordinate has no such document. An error means "could not
// read", and stops the walk.
type Documents interface {
	// Pom returns the bytes of the coordinate's .pom file.
	Pom(coordinate string) (data []byte, found bool, err error)
	// SBOM returns the bytes of the stored SBOM of the coordinate.
	SBOM(coordinate string) (data []byte, found bool, err error)
	// Descriptor returns the ExtensionDescriptor entry of the coordinate's
	// main jar. found is false when there is no main jar, or the jar has no
	// such entry.
	Descriptor(coordinate string) (data []byte, found bool, err error)
}

// Closed is the answer of a walk that finished.
type Closed struct {
	// Reached maps every stored coordinate an edge reached to the rule of
	// the first edge that reached it. A seed is in it only when the edge of
	// another coordinate reached it too.
	Reached map[string]string
	// DeadEnds are the walked coordinates whose pom is not XML.
	DeadEnds map[string]struct{}
	// Precaution maps every stored coordinate that only a broken one's
	// artifact keeps to that rule (engine.KeptAsPrecaution). A coordinate an
	// edge reached is not in it.
	Precaution map[string]string
	// Broken are the places the walk could not read, in the order found.
	// Referrer is the walked coordinate whose edges are unknown because of
	// it; it is Coordinate itself, or the coordinate whose parent or BOM
	// Coordinate is.
	Broken []Broken
}

// Broken is one coordinate whose closure is unknown.
type Broken struct {
	Incomplete
	Referrer string
}

// Incomplete is where the walk could not read, and why. As the answer of
// From it is a walk that stopped: nothing it found may be used.
type Incomplete struct {
	Coordinate, Reason string
}

// From walks the closure over the seeds. hosted is every
// groupId:artifactId:version this store holds. Exactly one of the two
// results is set; Incomplete only when the walk passed its limit.
func From(seeds, hosted map[string]struct{}, documents Documents) (*Closed, *Incomplete) {
	w := &walk{
		hosted: hosted, hostedArtifacts: map[string][]string{}, documents: documents,
		poms: map[string]*pom{}, models: map[string]*model{}, deadEnds: map[string]struct{}{},
	}
	for coordinate := range hosted {
		artifact := artifactOf(coordinate)
		w.hostedArtifacts[artifact] = append(w.hostedArtifacts[artifact], coordinate)
	}
	for _, versions := range w.hostedArtifacts {
		sort.Slice(versions, func(i, j int) bool { return compareUTF16(versions[i], versions[j]) < 0 })
	}
	return w.run(seeds)
}

// artifactOf returns groupId:artifactId of groupId:artifactId:version.
func artifactOf(coordinate string) string {
	if colon := strings.LastIndexByte(coordinate, ':'); colon >= 0 {
		return coordinate[:colon]
	}
	return coordinate
}

type edge struct {
	target, rule string
	// precaution: the edge is no reference, it keeps the artifact of a
	// broken coordinate.
	precaution bool
}

// gap is why a walk stops. It becomes an Incomplete.
type gap struct {
	coordinate, reason string
	// artifact is the stored groupId:artifactId a reference names whose
	// version could not be resolved; "" when not known.
	artifact string
}

func (g *gap) Error() string { return g.coordinate + ": " + g.reason }

type walk struct {
	hosted map[string]struct{}
	// hostedArtifacts are the stored versions of each groupId:artifactId,
	// sorted.
	hostedArtifacts map[string][]string
	documents       Documents
	// poms holds every pom read so far; nil for one that is not XML.
	poms     map[string]*pom
	models   map[string]*model
	deadEnds map[string]struct{}
}

func (w *walk) isHosted(coordinate string) bool {
	_, ok := w.hosted[coordinate]
	return ok
}

func (w *walk) run(seeds map[string]struct{}) (*Closed, *Incomplete) {
	reached := map[string]string{}
	visited := map[string]struct{}{}
	// Sorted, so two runs over one store walk in one order and name the
	// same first edge.
	sorted := make([]string, 0, len(seeds))
	for seed := range seeds {
		sorted = append(sorted, seed)
	}
	sort.Slice(sorted, func(i, j int) bool { return compareUTF16(sorted[i], sorted[j]) < 0 })
	var pending []string
	for _, seed := range sorted {
		if _, seen := visited[seed]; w.isHosted(seed) && !seen {
			visited[seed] = struct{}{}
			pending = append(pending, seed)
		}
	}
	var broken []Broken
	brokenAt := map[string]struct{}{}
	precaution := map[string]string{}
	read := 0
	for len(pending) > 0 {
		read++
		if read > MaxCoordinatesRead {
			return nil, &Incomplete{pending[0], "the walk passed " + strconv.Itoa(MaxCoordinatesRead) + " coordinates"}
		}
		referrer := pending[0]
		pending = pending[1:]
		// On a stop, the edges found before it still count.
		edges, stop := w.edgesOf(referrer)
		if stop != nil {
			// One entry per place: a broken parent is read again when it is
			// walked itself, and fails the same way.
			if _, known := brokenAt[stop.coordinate]; !known {
				brokenAt[stop.coordinate] = struct{}{}
				broken = append(broken, Broken{Incomplete{stop.coordinate, stop.reason}, referrer})
			}
			// The closure of referrer is unknown: keep every stored version
			// of its artifact, of the one the walk stopped at, and of the
			// artifact a reference names that could not be resolved.
			keepAll := func(at, artifact string) {
				for _, version := range w.hostedArtifacts[artifact] {
					edges = append(edges, edge{target: version, rule: engine.KeptAsPrecaution(at, artifact), precaution: true})
				}
			}
			keepAll(referrer, artifactOf(referrer))
			keepAll(stop.coordinate, artifactOf(stop.coordinate))
			if stop.artifact != "" {
				keepAll(stop.coordinate, stop.artifact)
			}
		}
		for _, e := range edges {
			if !w.isHosted(e.target) || e.target == referrer {
				continue
			}
			kept := reached
			if e.precaution {
				kept = precaution
			}
			if _, has := kept[e.target]; !has {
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
	return &Closed{Reached: reached, DeadEnds: w.deadEnds, Precaution: precaution, Broken: broken}, nil
}

// edgesOf returns the edges that leave one coordinate.
func (w *walk) edgesOf(coordinate string) ([]edge, *gap) {
	var edges []edge
	m, stop := w.model(coordinate, 0)
	if stop != nil {
		return edges, stop
	}
	if m == nil {
		// The pom was read and is not XML: Maven cannot resolve this
		// coordinate, so nothing builds through it.
		w.deadEnds[coordinate] = struct{}{}
		return edges, nil
	}
	sbomBytes, hasSBOM, err := w.documents.SBOM(coordinate)
	if err != nil {
		return edges, &gap{coordinate: coordinate, reason: "its SBOM could not be read (" + bounded(err.Error()) + ")"}
	}
	if hasSBOM {
		components, err := sbomComponents(sbomBytes)
		if err != nil {
			return edges, &gap{coordinate: coordinate, reason: "its SBOM does not parse as CycloneDX JSON (" + bounded(err.Error()) + ")"}
		}
		for _, component := range components {
			edges = append(edges, edge{target: component, rule: NamedBySBOM + coordinate})
		}
	}

	descriptor, hasDescriptor, err := w.documents.Descriptor(coordinate)
	if err != nil {
		return edges, &gap{coordinate: coordinate, reason: "its jar could not be read for " + ExtensionDescriptor + " (" + bounded(err.Error()) + ")"}
	}
	if hasDescriptor {
		deployment, stop := deploymentArtifact(coordinate, descriptor)
		if stop != nil {
			return edges, stop
		}
		if deployment != "" {
			edges = append(edges, edge{target: deployment, rule: DeploymentOf + coordinate})
		}
	}

	if m.parent != "" {
		edges = append(edges, edge{target: m.parent, rule: ParentOf + coordinate})
	}
	for _, imported := range m.pom.imports() {
		target, stop := w.coordinateOf(m, imported, "imported BOM", 0)
		if stop != nil {
			return edges, stop
		}
		if target != "" {
			edges = append(edges, edge{target: target, rule: ImportedBy + coordinate})
		}
	}
	if !hasSBOM {
		for _, dependency := range m.pom.dependencies {
			target, stop := w.coordinateOf(m, dependency, "dependency", 0)
			if stop != nil {
				return edges, stop
			}
			if target != "" {
				edges = append(edges, edge{target: target, rule: DependencyOf + coordinate + WhichHasNoSBOM})
			}
		}
	}
	return edges, nil
}

// coordinateOf resolves a reference in a model. It returns "" when the
// reference's groupId:artifactId is not stored here at any version. A
// reference to a stored artifact that cannot be resolved is a gap.
func (w *walk) coordinateOf(m *model, reference rawRef, what string, depth int) (string, *gap) {
	groupID := resolve(reference.groupID, m.properties)
	artifactID := resolve(reference.artifactID, m.properties)
	if groupID == "" || artifactID == "" {
		return "", &gap{coordinate: m.coordinate, reason: "its " + what + " " + reference.String() + " has an unresolvable groupId or artifactId"}
	}
	artifact := groupID + ":" + artifactID
	if _, ok := w.hostedArtifacts[artifact]; !ok {
		return "", nil
	}
	var version string
	if reference.version == "" {
		var stop *gap
		if version, stop = w.managedVersion(m, groupID, artifactID, depth); stop != nil {
			return "", stop
		}
	} else {
		version = resolve(reference.version, m.properties)
	}
	if version == "" || isRange(version) {
		return "", &gap{coordinate: m.coordinate, reason: "its " + what + " " + reference.String() + " has a version this rule cannot resolve", artifact: artifact}
	}
	return artifact + ":" + version, nil
}

// managedVersion returns the version the model's dependencyManagement gives
// groupId:artifactId: its own and inherited entries first (child before
// parent), then the entries of the stored BOMs it imports, each read in the
// BOM's own model. "" when none does.
func (w *walk) managedVersion(m *model, groupID, artifactID string, depth int) (string, *gap) {
	if depth > MaxChainDepth {
		return "", &gap{coordinate: m.coordinate, reason: "its imported BOMs nest deeper than " + strconv.Itoa(MaxChainDepth)}
	}
	for _, managed := range m.managed {
		if !managed.isImport() &&
			groupID == resolve(managed.groupID, m.properties) &&
			artifactID == resolve(managed.artifactID, m.properties) {
			// The first entry decides, also when it has no version.
			return resolve(managed.version, m.properties), nil
		}
	}
	for _, imported := range m.managed {
		if !imported.isImport() {
			continue
		}
		bom := w.coordinateOfImport(m, imported)
		if bom == "" {
			continue
		}
		bomModel, stop := w.model(bom, depth+1)
		if stop != nil {
			return "", stop
		}
		if bomModel == nil {
			continue
		}
		version, stop := w.managedVersion(bomModel, groupID, artifactID, depth+1)
		if stop != nil {
			return "", stop
		}
		if version != "" {
			return version, nil
		}
	}
	return "", nil
}

// coordinateOfImport returns the coordinate of an imported BOM when it
// resolves and is stored here, else "".
func (w *walk) coordinateOfImport(m *model, imported rawRef) string {
	groupID := resolve(imported.groupID, m.properties)
	artifactID := resolve(imported.artifactID, m.properties)
	version := resolve(imported.version, m.properties)
	if groupID == "" || artifactID == "" || version == "" {
		return ""
	}
	coordinate := groupID + ":" + artifactID + ":" + version
	if !w.isHosted(coordinate) {
		return ""
	}
	return coordinate
}

// model builds the effective model of a stored coordinate's pom: its
// properties and managed entries over those of the stored parent chain, and
// the parent's coordinate. It returns nil when the pom is not XML: such a
// parent or BOM gives nothing, and a version that needed it stays
// unresolved.
func (w *walk) model(coordinate string, depth int) (*model, *gap) {
	if known := w.models[coordinate]; known != nil {
		return known, nil
	}
	if depth > MaxChainDepth {
		return nil, &gap{coordinate: coordinate, reason: "its parent chain is deeper than " + strconv.Itoa(MaxChainDepth)}
	}
	p, stop := w.pom(coordinate)
	if stop != nil || p == nil {
		return nil, stop
	}

	// The parent's coordinates are read with the pom's own values only, as
	// Maven does: a parent's version cannot come from a property that the
	// parent itself would give.
	own := map[string]string{}
	for name, value := range p.properties {
		own[name] = value
	}
	builtins(own, p)
	parent := ""
	var inherited *model
	if p.parent != nil {
		groupID := resolve(p.parent.groupID, own)
		artifactID := resolve(p.parent.artifactID, own)
		version := resolve(p.parent.version, own)
		if groupID == "" || artifactID == "" {
			return nil, &gap{coordinate: coordinate, reason: "its parent " + p.parent.String() + " has an unresolvable groupId or artifactId"}
		}
		if _, ok := w.hostedArtifacts[groupID+":"+artifactID]; ok {
			if version == "" || isRange(version) {
				return nil, &gap{coordinate: coordinate, reason: "its parent " + p.parent.String() + " has a version this rule cannot resolve", artifact: groupID + ":" + artifactID}
			}
			parent = groupID + ":" + artifactID + ":" + version
			if w.isHosted(parent) {
				if inherited, stop = w.model(parent, depth+1); stop != nil {
					return nil, stop
				}
			}
		}
	}

	properties := map[string]string{}
	if inherited != nil {
		for name, value := range inherited.properties {
			properties[name] = value
		}
	}
	for name, value := range p.properties {
		properties[name] = value
	}
	// The built-ins are the child's values: an inherited ${project.version}
	// is the child's version.
	builtins(properties, p)
	managed := append([]rawRef{}, p.managed...)
	if inherited != nil {
		managed = append(managed, inherited.managed...)
	}
	m := &model{coordinate: coordinate, pom: p, properties: properties, managed: managed, parent: parent}
	w.models[coordinate] = m
	return m, nil
}

// pom returns the parsed pom of one stored coordinate, or nil when its
// bytes were read and are not XML. A missing or unreadable pom is a gap: it
// says nothing about what the pom names.
func (w *walk) pom(coordinate string) (*pom, *gap) {
	if known, ok := w.poms[coordinate]; ok {
		return known, nil
	}
	data, found, err := w.documents.Pom(coordinate)
	if err != nil {
		return nil, &gap{coordinate: coordinate, reason: "its pom could not be read (" + bounded(err.Error()) + ")"}
	}
	if !found {
		return nil, &gap{coordinate: coordinate, reason: "it has no pom in this store, so its parent and imported BOMs cannot be followed"}
	}
	p, unsure := parsePom(data)
	if unsure != "" {
		// Not a Java sentence. The Go XML reader refused the bytes for a
		// reason that does not prove the Java reader refuses them too. A
		// dead end here could drop an edge, so the walk stops instead.
		return nil, &gap{coordinate: coordinate, reason: "its pom could not be read (" + bounded(unsure) + ")"}
	}
	w.poms[coordinate] = p
	return p, nil
}

// model is the effective model of a stored pom.
type model struct {
	coordinate string
	pom        *pom
	properties map[string]string
	managed    []rawRef
	// parent is the parent's coordinate when this store holds the parent's
	// artifact, else "".
	parent string
}

// builtins sets project.* and its other names from the pom's own
// coordinates. A value that is missing or still holds "${" is not set.
func builtins(properties map[string]string, p *pom) {
	put(properties, p.groupID, "project.groupId", "pom.groupId", "groupId")
	put(properties, p.version, "project.version", "pom.version", "version")
	put(properties, p.artifactID, "project.artifactId", "pom.artifactId", "artifactId")
	if p.parent != nil {
		put(properties, p.parent.groupID, "project.parent.groupId", "parent.groupId")
		put(properties, p.parent.version, "project.parent.version", "parent.version")
	}
}

func put(properties map[string]string, value string, names ...string) {
	if value == "" || strings.Contains(value, "${") {
		return
	}
	for _, name := range names {
		properties[name] = value
	}
}

// isRange: a version range names no single version, so no keep follows
// from it.
func isRange(version string) bool { return strings.ContainsAny(version, "[(,") }

// resolve replaces every ${name} in value from properties, again and again
// (16 rounds at most), so a property defined by another one resolves. It
// returns "" when value is "", when a name is unknown, when a "${" is not
// closed, or when the text does not settle.
func resolve(value string, properties map[string]string) string {
	if value == "" {
		return ""
	}
	current := value
	for round := 0; round < 16; round++ {
		if !strings.Contains(current, "${") {
			return javaTrim(current)
		}
		var out strings.Builder
		from := 0
		for {
			open := strings.Index(current[from:], "${")
			if open < 0 {
				out.WriteString(current[from:])
				break
			}
			open += from
			end := strings.IndexByte(current[open:], '}')
			if end < 0 {
				return ""
			}
			end += open
			replacement, known := properties[current[open+2:end]]
			if !known {
				return ""
			}
			out.WriteString(current[from:open])
			out.WriteString(replacement)
			from = end + 1
		}
		current = out.String()
	}
	return ""
}

// deploymentArtifact returns the groupId:artifactId:version that a
// descriptor's "deployment-artifact" names, or "" when it names none.
//
// Quarkus writes groupId:artifactId[:classifier[:type]]:version. A value of
// another shape is a gap, not "no edge": it is the one line that names what
// every consumer's build resolves.
func deploymentArtifact(coordinate string, descriptor []byte) (string, *gap) {
	properties, err := loadProperties(descriptor)
	if err != nil {
		return "", &gap{coordinate: coordinate, reason: "its " + ExtensionDescriptor + " does not parse (" + bounded(err.Error()) + ")"}
	}
	value, has := properties["deployment-artifact"]
	if !has || javaBlank(value) {
		return "", nil
	}
	parts := strings.Split(javaTrim(value), ":")
	named := ""
	if len(parts) >= 3 && len(parts) <= 5 {
		named = join(javaTrim(parts[0]), javaTrim(parts[1]), javaTrim(parts[len(parts)-1]))
	}
	if named == "" {
		return "", &gap{coordinate: coordinate, reason: "its " + ExtensionDescriptor + " names deployment-artifact " + bounded(value) + ", which is not groupId:artifactId:version"}
	}
	return named, nil
}

// join returns groupId:artifactId:version, or "" when a part is blank.
func join(groupID, artifactID, version string) string {
	if javaBlank(groupID) || javaBlank(artifactID) || javaBlank(version) {
		return ""
	}
	return groupID + ":" + artifactID + ":" + version
}
