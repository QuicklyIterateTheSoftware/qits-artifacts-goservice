package mavengc

import (
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"strings"
)

// The pom reader of the keep closure (MavenKeepClosure.Pom).
//
// It reads exactly what the Java reader reads and no more: of <project>,
// the direct children groupId, artifactId, version, parent, properties,
// dependencyManagement/dependencies/dependency and dependencies/dependency.
// Not read: plugins, profiles, optional, exclusions, classifier, type,
// relativePath, repositories.
//
// The Java service parses with the JDK's DOM parser; this file uses
// encoding/xml. The two do not accept the same inputs, so a pom has three
// outcomes here, not two:
//
//   - parsed;
//   - not XML (a dead end, as in Java), only where it is certain that the
//     Java parser refuses the bytes too;
//   - not sure: the Go reader refused the bytes for a reason that does not
//     prove the Java parser refuses them (another encoding, XML 1.1, a name
//     Go does not take). The walk then stops and everything is kept.
//
// Where Go accepts what the Java parser refuses (for example an undeclared
// namespace prefix is fine for both, but Go also takes some bad names), the
// pom counts as parsed and its edges are followed. That keeps more, never
// less.

// rawRef is one <parent> or <dependency> as written: trimmed text, nothing
// resolved. "" is "not there".
type rawRef struct {
	groupID, artifactID, version, scope string
}

func (r rawRef) isImport() bool { return r.scope == "import" }

// String is the spelling in a report line. The Java service prints "null"
// for a missing groupId or artifactId.
func (r rawRef) String() string {
	orNull := func(s string) string {
		if s == "" {
			return "null"
		}
		return s
	}
	version := r.version
	if version == "" {
		version = "(no version)"
	}
	return orNull(r.groupID) + ":" + orNull(r.artifactID) + ":" + version
}

// pom is a pom as written: its own coordinates (the parent's where it has
// none), its parent, its literal properties, its managed entries (imports
// included) and its dependencies that are not test scoped.
type pom struct {
	groupID, artifactID, version string
	parent                       *rawRef
	properties                   map[string]string
	managed, dependencies        []rawRef
}

// imports returns the import-scoped managed entries: the BOMs this pom
// itself imports.
func (p *pom) imports() []rawRef {
	var out []rawRef
	for _, m := range p.managed {
		if m.isImport() {
			out = append(out, m)
		}
	}
	return out
}

// element is one kept element of the document: its name as written (with a
// prefix, if any), its own text and its kept child elements.
type element struct {
	name     string
	text     strings.Builder
	children []*element
}

func (e *element) all(name string) []*element {
	var found []*element
	if e == nil {
		return found
	}
	for _, c := range e.children {
		if name == "" || c.name == name {
			found = append(found, c)
		}
	}
	return found
}

func (e *element) first(name string) *element {
	if found := e.all(name); len(found) > 0 {
		return found[0]
	}
	return nil
}

// childText returns the trimmed text of the first child of that name, or "".
func (e *element) childText(name string) string {
	if c := e.first(name); c != nil {
		return javaTrim(c.text.String())
	}
	return ""
}

func rawOf(e *element) rawRef {
	return rawRef{e.childText("groupId"), e.childText("artifactId"), e.childText("version"), e.childText("scope")}
}

// parsePom reads a pom. It returns the pom; or nil and "" when the bytes
// are not an XML <project> (a dead end); or nil and a reason when this
// reader cannot say (the caller stops the walk).
func parsePom(data []byte) (parsed *pom, unsure string) {
	project, unsure := rootOf(data)
	if project == nil {
		return nil, unsure
	}
	p := &pom{properties: map[string]string{}}
	if parentElement := project.first("parent"); parentElement != nil {
		parent := rawOf(parentElement)
		p.parent = &parent
	}
	for _, declared := range project.first("properties").all("") {
		if value := javaTrim(declared.text.String()); value != "" {
			if _, has := p.properties[declared.name]; !has {
				p.properties[declared.name] = value
			}
		}
	}
	for _, block := range project.first("dependencyManagement").all("dependencies") {
		for _, dependency := range block.all("dependency") {
			p.managed = append(p.managed, rawOf(dependency))
		}
	}
	for _, block := range project.all("dependencies") {
		for _, dependency := range block.all("dependency") {
			if reference := rawOf(dependency); reference.scope != "test" {
				p.dependencies = append(p.dependencies, reference)
			}
		}
	}
	p.groupID, p.artifactID, p.version = project.childText("groupId"), project.childText("artifactId"), project.childText("version")
	if p.parent != nil {
		if p.groupID == "" {
			p.groupID = p.parent.groupID
		}
		if p.version == "" {
			p.version = p.parent.version
		}
	}
	return p, ""
}

// keptBelow are the children of <project> whose own children are read.
var keptBelow = map[string]bool{"parent": true, "properties": true, "dependencyManagement": true, "dependencies": true}

// maxKeptDepth is the deepest element that is read:
// project/dependencyManagement/dependencies/dependency/groupId.
const maxKeptDepth = 5

// certainlyNotXML are the Go reader's failures that are failures of
// well-formed XML itself, so the Java parser fails on the same bytes.
var certainlyNotXML = []string{
	"unexpected EOF",
	"invalid character entity",
	"unquoted or missing attribute value",
	"attribute name without = in element",
	"unescaped < inside quoted string",
}

// rootOf returns the <project> element with the children the reader needs.
// nil and "" means "not an XML <project>"; nil and a reason means "cannot
// say".
//
// It reads raw tokens: the names stay as written ("m:project" is not
// "project", as for the Java parser, which does not know namespaces), and
// it checks itself that every end tag closes the open element.
func rootOf(data []byte) (root *element, unsure string) {
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	// UTF-16, UTF-32 and EBCDIC, by byte order mark or by the first bytes
	// of "<?xml". The Java parser reads these; this reader does not.
	for _, mark := range [][]byte{
		{0xFE, 0xFF}, {0xFF, 0xFE}, {0x00, 0x00, 0xFE, 0xFF},
		{0x00, 0x3C, 0x00, 0x3F}, {0x3C, 0x00, 0x3F, 0x00}, {0x00, 0x00, 0x00, 0x3C}, {0x3C, 0x00, 0x00, 0x00},
		{0x4C, 0x6F, 0xA7, 0x94},
	} {
		if bytes.HasPrefix(data, mark) {
			return nil, "its encoding is UTF-16, UTF-32 or EBCDIC, which this reader does not read"
		}
	}
	// A document starts with "<", after white space at most. Anything else
	// is not XML to any parser: the pom that is the one byte "x".
	if start := bytes.TrimLeft(data, " \t\r\n"); len(start) == 0 || start[0] != '<' {
		return nil, ""
	}

	unsupported := ""
	decoder := xml.NewDecoder(bytes.NewReader(data))
	decoder.Strict = true
	decoder.CharsetReader = func(label string, input io.Reader) (io.Reader, error) {
		switch strings.ToLower(label) {
		case "utf8":
			return input, nil
		case "iso-8859-1", "iso8859-1", "iso_8859-1", "latin1", "us-ascii", "ascii":
			return latin1{input}, nil
		}
		unsupported = label
		return nil, errors.New("unsupported")
	}

	// open[i] is the name of the open element at depth i+1; kept[i] is its
	// node, or nil when the reader does not need it.
	var open []string
	var kept []*element
	closed := false // the root element was closed
	for first := true; ; first = false {
		token, err := decoder.RawToken()
		if err == io.EOF {
			if root == nil || !closed {
				return nil, ""
			}
			return root, ""
		}
		if err != nil {
			if unsupported != "" {
				return nil, "its encoding " + unsupported + " is one this reader does not read"
			}
			message := err.Error()
			for _, certain := range certainlyNotXML {
				if strings.Contains(message, certain) {
					return nil, ""
				}
			}
			return nil, "this reader cannot parse it and cannot say that Maven cannot: " + message
		}
		switch t := token.(type) {
		case xml.ProcInst:
			// The XML declaration is only allowed as the very first bytes.
			if strings.EqualFold(t.Target, "xml") && (!first || !bytes.HasPrefix(data, []byte("<?xml"))) {
				return nil, ""
			}
		case xml.Directive:
			// A DOCTYPE is refused, as the Java service configures its
			// parser. No other directive may stand outside a DOCTYPE.
			return nil, ""
		case xml.Comment:
		case xml.CharData:
			if len(open) == 0 {
				// Text outside the root element.
				if len(bytes.TrimLeft(t, " \t\r\n")) != 0 {
					return nil, ""
				}
				continue
			}
			if node := kept[len(kept)-1]; node != nil {
				node.text.Write(t)
			}
		case xml.StartElement:
			if len(open) == 0 && root != nil {
				return nil, "" // a second root element
			}
			seen := map[string]struct{}{}
			for _, a := range t.Attr {
				name := written(a.Name)
				if _, twice := seen[name]; twice {
					return nil, "" // an attribute twice
				}
				seen[name] = struct{}{}
			}
			name := written(t.Name)
			var node *element
			switch depth := len(open) + 1; {
			case depth == 1:
				if name != "project" {
					// The parse may still fail later, but the answer is
					// the same: not an XML <project>.
					return nil, ""
				}
				node = &element{name: name}
				root = node
			case depth <= maxKeptDepth && kept[len(kept)-1] != nil && (depth == 2 || keptBelow[open[1]]):
				node = &element{name: name}
				kept[len(kept)-1].children = append(kept[len(kept)-1].children, node)
			}
			open = append(open, name)
			kept = append(kept, node)
		case xml.EndElement:
			if len(open) == 0 || open[len(open)-1] != written(t.Name) {
				return nil, "" // an end tag that closes nothing, or another element
			}
			open, kept = open[:len(open)-1], kept[:len(kept)-1]
			if len(open) == 0 {
				closed = true
			}
		}
	}
}

// written is an element or attribute name as it stands in the document.
// RawToken puts a prefix into Space.
func written(name xml.Name) string {
	if name.Space == "" {
		return name.Local
	}
	return name.Space + ":" + name.Local
}

// latin1 decodes ISO-8859-1 (and US-ASCII) into UTF-8.
type latin1 struct{ in io.Reader }

func (l latin1) Read(p []byte) (int, error) {
	// One input byte gives two output bytes at most.
	buffer := make([]byte, len(p)/2)
	if len(buffer) == 0 {
		buffer = make([]byte, 1)
		if len(p) < 2 {
			return 0, io.ErrShortBuffer
		}
	}
	n, err := l.in.Read(buffer)
	out := p[:0]
	for _, b := range buffer[:n] {
		if b < 0x80 {
			out = append(out, b)
		} else {
			out = append(out, 0xC0|b>>6, 0x80|b&0x3F)
		}
	}
	return len(out), err
}
