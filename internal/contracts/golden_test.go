package contracts_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/contracts/states"
	"qits.wohlben.eu/qits-integrations-golib/contracts"
)

// The golden masters are the Java service's (golden-masters/, copied from
// qits-artifacts-service): 54 states, 145 recorded operations. The consumers
// write their pacts and stubs from them, so this service must give the same
// answers.
//
// The library's contracts.CheckGoldenMasters cannot replay this set: the
// Java recorder of this service sends binary and text bodies, records text
// answers verbatim (html, md, yml, txt), and replaces values that depend on
// the whole store (frozen.volatile). So the replay is here, a port of the
// Java GoldenMasterRecordingTest and Freezer in compare mode:
//
//	set the state up on a fresh service
//	send the recorded request, as the caller the Java suite names
//	compare the status and the recorded response headers
//	reduce the answer as the recorder did (filter, sort, drop, volatile)
//	freeze ids and instants, and compare with the committed file, key order included
//
// Nothing is ever rewritten: the Java recordings stay the truth until the
// cutover. An operation the Java service does not have (the backfill) is
// recorded here: with QITS_GOLDEN_UPDATE=true, an answer file the index names
// and that does not exist yet is written from the service's answer, reduced
// and frozen as the replay reduces and freezes it. The index entry (state,
// request, status, frozen) is written by hand, as for every Go provider. To
// record an answer again, delete its file first.

// TestGoldenMasters replays every recorded operation, one sub-test each,
// grouped by the family that serves the operation:
//
//	go test ./internal/contracts/ -run 'TestGoldenMasters/maven' -v
func TestGoldenMasters(t *testing.T) {
	index := readGoldenIndex(t)
	dir := goldenDir(t)
	p := newFront(t)

	type item struct {
		state goldenState
		op    goldenOp
	}
	byFamily := map[string][]item{}
	named := map[string]bool{"index.json": true}
	n := 0
	for _, state := range index.States {
		for _, op := range state.Operations {
			n++
			if op.File != nil {
				named[*op.File] = true
			}
			family := states.FamilyOf(op.Method, op.Path)
			byFamily[family] = append(byFamily[family], item{state, op})
		}
	}
	for _, family := range sortedKeys(byFamily) {
		t.Run(family, func(t *testing.T) {
			for _, it := range byFamily[family] {
				name := it.state.Slug + "/" + it.op.OperationID
				t.Run(name, func(t *testing.T) {
					reason := replay(t, p, dir, it.state, it.op)
					status.add(result{kind: kindGolden, family: family, name: name, reason: reason})
					if reason != "" {
						t.Error(reason)
					}
				})
			}
		})
	}
	// A committed answer no operation names is stale, as in the Java test.
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		if !named[filepath.ToSlash(rel)] {
			t.Errorf("%s is a golden master no operation of the index records", rel)
		}
		return nil
	})
	t.Logf("%d recorded operations replayed", n)
	status.flush(t)
}

// replayRule is what the Java recorder did to one operation's answer beyond
// what the index says (GoldenMasterRecordingTest's Op: filtered, kept,
// sorted, drop).
type replayRule struct {
	// filteredOn: the listFilteredTo array keeps the entries that name this
	// one param; "" keeps the entries that name any param.
	filteredOn string
	// keptField and keptValues: the array keeps the entries whose field is
	// one of the values, instead.
	keptField  string
	keptValues []string
	kept       bool
	// sortedBy: the array is sorted by this field.
	sortedBy string
	// dropped: top-level members removed from the answer.
	dropped []string
}

// The ten seeded repositories (ProviderStates.SEEDED_REPOSITORIES).
var seededRepositories = []string{"ci-screenshots", "ci-videos", "ci-baselines", "qits", "npm", "maven", "daemons", "docs", "sboms", "go"}

// Lists and figures of a GC answer that depend on the whole store
// (STORE_WIDE_LISTS).
var storeWideLists = []string{"configuration", "repositories", "types", "untouchable"}

// replayRules, by operationId; the key "<slug>/<operationId>" wins.
var replayRules = map[string]replayRule{
	"listDaemons":                             {filteredOn: "daemon"},
	"listImages":                              {filteredOn: "image"},
	"listNpmPackages":                         {filteredOn: "npmPackage"},
	"listMavenPackages":                       {filteredOn: "mavenPackage"},
	"listDocsSiteSummaries":                   {filteredOn: "docsSite"},
	"planGcRepositoriesWithSuppliedPins":      {filteredOn: "repository"},
	"a-published-routes-bundle/listDocsSites": {filteredOn: "site"},
	"a-published-routes-bundle-with-kinds-and-viewports/listDocsSites": {filteredOn: "site"},
	"listRepositories":       {kept: true, keptField: "name", keptValues: seededRepositories, sortedBy: "name"},
	"listArtifactRecords":    {kept: true, keptField: "id"},
	"getGcPlan":              {dropped: append([]string{"sweep"}, storeWideLists...)},
	"planGcWithSuppliedPins": {dropped: append([]string{"sweep"}, storeWideLists...)},
	"sweepGc":                {dropped: storeWideLists},
	"uploadBlob":             {dropped: []string{"existing"}},
}

// keptInstants are the states whose instants the Java recorder kept as
// answered: each pins them to fixed values itself (KEPT_INSTANTS).
var keptInstants = map[string]bool{
	"a docs catalog of every kind":           true,
	"a published markdown docs bundle":       true,
	"a published markdown docs bundle image": true,
	"a published apidocs bundle":             true,
}

var templateParam = regexp.MustCompile(`\{([^}]+)\}`)

// pathEncoded is a param value as it goes into a path: literal where RFC
// 3986 allows it in a path (the slashes of a docs path and the @ of a scoped
// site too), percent-encoded elsewhere (GoldenMasterRecordingTest.pathEncoded).
func pathEncoded(value string) string {
	var b strings.Builder
	for _, c := range []byte(value) {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', strings.IndexByte("-._~!$&'()*+,;=:@/%", c) >= 0:
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// replay runs one recorded operation and returns "" when the service answers
// as the recording, else one line on the first difference.
func replay(t *testing.T, p *front, dir string, state goldenState, op goldenOp) string {
	params, err := p.setUp(t, state.Name)
	if err != nil {
		return setupReason(err)
	}
	freezer := newFreezer(params, state.Params, keptInstants[state.Name])
	for _, k := range sortedKeys(params) {
		if got, want := freezer.ids(params[k]), state.Params[k]; got != want {
			return fmt.Sprintf("state params: %s is %q, the index records %q", k, got, want)
		}
	}
	if len(params) != len(state.Params) {
		return fmt.Sprintf("state params: the set-up returns %v, the index records %v", sortedKeys(params), sortedKeys(state.Params))
	}

	missing := ""
	expand := func(s string, encode bool) string {
		return templateParam.ReplaceAllStringFunc(s, func(m string) string {
			v, ok := params[m[1:len(m)-1]]
			if !ok {
				missing = m
			}
			if encode {
				return pathEncoded(v)
			}
			return v
		})
	}
	target := p.url + expand(op.Path, true)
	if len(op.Query) > 0 {
		q := url.Values{}
		for name, v := range op.Query {
			q.Set(name, v)
		}
		target += "?" + q.Encode()
	}
	var body io.Reader
	switch {
	case op.BodyBase64 != nil:
		raw, err := base64.StdEncoding.DecodeString(*op.BodyBase64)
		if err != nil {
			t.Fatalf("the index's bodyBase64 of %s is not base64: %v", op.OperationID, err)
		}
		body = bytes.NewReader(raw)
	case len(op.Body) > 0 && string(op.Body) != "null":
		if op.Body[0] == '"' {
			// A text body: the index holds it as a JSON string.
			var text string
			if err := json.Unmarshal(op.Body, &text); err != nil {
				t.Fatal(err)
			}
			body = strings.NewReader(text)
		} else {
			// A JSON body, sent compact with its key order, as Jackson's toString.
			var compact bytes.Buffer
			if err := json.Compact(&compact, op.Body); err != nil {
				t.Fatal(err)
			}
			body = &compact
		}
	}
	req, err := http.NewRequestWithContext(t.Context(), op.Method, target, body)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil && op.ContentType != "" {
		req.Header.Set("Content-Type", op.ContentType)
	}
	p.authorize(req, callerOperator)
	for name, v := range op.Headers {
		// Not Header.Set: an X-Artifacts-Meta-* name keeps its spelling.
		req.Header[name] = []string{expand(v, false)}
	}
	if missing != "" {
		return fmt.Sprintf("state params: the request names %s, which the set-up does not return", missing)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return "the request failed: " + oneLine(err.Error())
	}
	answer, err := io.ReadAll(res.Body)
	res.Body.Close()
	if err != nil {
		return "the answer broke off: " + oneLine(err.Error())
	}

	if res.StatusCode != op.Status {
		if res.StatusCode == http.StatusNotImplemented {
			return "stub (501)"
		}
		return fmt.Sprintf("status %d, want %d: %s", res.StatusCode, op.Status, oneLine(string(answer)))
	}
	for _, name := range sortedKeys(op.ResponseHeaders) {
		if got, want := res.Header.Get(name), op.ResponseHeaders[name]; got != want {
			return fmt.Sprintf("header %s differs: got %q, want %q", name, got, want)
		}
	}
	if op.File == nil {
		return "" // a HEAD, a refusal, raw bytes: the status and the headers are the answer
	}
	file := filepath.Join(dir, filepath.FromSlash(*op.File))
	committed, err := os.ReadFile(file)
	record := errors.Is(err, fs.ErrNotExist) && contracts.Updating()
	if err != nil && !record {
		t.Fatal(err)
	}
	if record && !strings.HasSuffix(*op.File, ".json") {
		t.Fatalf("%s: only a JSON answer is recorded", *op.File)
	}
	if !strings.HasSuffix(*op.File, ".json") {
		// A text answer, recorded verbatim.
		if !bytes.Equal(answer, committed) {
			return fmt.Sprintf("body differs: %d bytes of text, the recording holds %d", len(answer), len(committed))
		}
		return ""
	}
	got, err := decodeOrdered(answer)
	if err != nil {
		return "body differs: no JSON: " + oneLine(string(answer))
	}
	rule, ok := replayRules[state.Slug+"/"+op.OperationID]
	if !ok {
		rule = replayRules[op.OperationID]
	}
	if o, ok := got.(*ordered); ok {
		for _, member := range rule.dropped {
			o.remove(member)
		}
	}
	lists := append([]string{}, op.Frozen.AlsoFilteredTo...)
	if op.Frozen.ListFilteredTo != nil {
		lists = append([]string{*op.Frozen.ListFilteredTo}, lists...)
	}
	for _, path := range lists {
		if why := filterList(got, path, rule, params); why != "" {
			return "body differs: " + why
		}
	}
	for _, path := range op.Frozen.Volatile {
		got = storeIndependent(got, pathSegments(path))
	}
	got, err = freezer.freeze(got)
	if err != nil {
		return "body differs: " + err.Error()
	}
	if record {
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, indented(got), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("recorded golden-masters/%s", *op.File)
		return ""
	}
	want, err := decodeOrdered(committed)
	if err != nil {
		t.Fatalf("golden-masters/%s is not JSON: %v", *op.File, err)
	}
	if why := firstDifference(got, want, "$"); why != "" {
		return "body differs at " + why
	}
	return ""
}

// filterList reduces the array at path to the entries the state made, and
// sorts it when the rule says so (GoldenMasterRecordingTest.recordable).
func filterList(root any, path string, rule replayRule, params map[string]string) string {
	keys := pathSegments(path)
	node := root
	for _, k := range keys[:len(keys)-1] {
		o, ok := node.(*ordered)
		if !ok {
			return path + " is no array"
		}
		node = o.vals[k]
	}
	o, ok := node.(*ordered)
	if !ok {
		return path + " is no array"
	}
	last := keys[len(keys)-1]
	list, ok := o.vals[last].([]any)
	if !ok {
		return path + " is no array"
	}
	var values []string
	if rule.filteredOn != "" {
		values = []string{params[rule.filteredOn]}
	} else {
		for _, v := range params {
			values = append(values, v)
		}
	}
	kept := []any{}
	for _, e := range list {
		keep := false
		if rule.kept {
			field := ""
			if eo, ok := e.(*ordered); ok {
				field, _ = eo.vals[rule.keptField].(string)
			}
			for _, v := range rule.keptValues {
				keep = keep || v == field
			}
		} else {
			text := compact(e)
			for _, v := range values {
				keep = keep || strings.Contains(text, v)
			}
		}
		if keep {
			kept = append(kept, e)
		}
	}
	if rule.sortedBy != "" {
		field := func(e any) string {
			if eo, ok := e.(*ordered); ok {
				s, _ := eo.vals[rule.sortedBy].(string)
				return s
			}
			return ""
		}
		sort.SliceStable(kept, func(i, j int) bool { return field(kept[i]) < field(kept[j]) })
	}
	o.vals[last] = kept
	return ""
}

// storeIndependent replaces the value at a frozen.volatile path, which
// depends on the whole store: a number by 0, a string by "", an array by [].
// A "*" segment is every element of an array or every member of an object.
func storeIndependent(v any, path []string) any {
	if len(path) == 0 {
		switch v.(type) {
		case json.Number:
			return json.Number("0")
		case string:
			return ""
		case []any:
			return []any{}
		}
		return v
	}
	if path[0] == "*" {
		switch t := v.(type) {
		case []any:
			for i := range t {
				t[i] = storeIndependentElement(t[i], path[1:])
			}
		case *ordered:
			for _, k := range t.keys {
				t.vals[k] = storeIndependentElement(t.vals[k], path[1:])
			}
		}
		return v
	}
	if o, ok := v.(*ordered); ok {
		if child, ok := o.vals[path[0]]; ok {
			o.vals[path[0]] = storeIndependent(child, path[1:])
		}
	}
	return v
}

// storeIndependentElement is storeIndependent for an element named by "*":
// the element itself is never emptied as an array.
func storeIndependentElement(v any, path []string) any {
	if len(path) == 0 {
		if _, isList := v.([]any); isList {
			return v
		}
	}
	return storeIndependent(v, path)
}

// pathSegments splits a JSONPath ($.a.b[*].c) into keys, "*" for [*].
func pathSegments(path string) []string {
	var out []string
	for _, part := range strings.Split(strings.TrimPrefix(path, "$."), ".") {
		name, rest, _ := strings.Cut(part, "[")
		out = append(out, name)
		for rest != "" {
			out = append(out, "*")
			_, rest, _ = strings.Cut(rest, "[")
		}
	}
	return out
}

// ordered is a JSON object with its keys in their order: the order is part
// of what a recording holds.
type ordered struct {
	keys []string
	vals map[string]any
}

func (o *ordered) remove(key string) {
	if _, ok := o.vals[key]; !ok {
		return
	}
	delete(o.vals, key)
	for i, k := range o.keys {
		if k == key {
			o.keys = append(o.keys[:i], o.keys[i+1:]...)
			return
		}
	}
}

func decodeOrdered(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	v, err := decodeValue(dec)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("more than one JSON value")
	}
	return v, nil
}

func decodeValue(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	d, ok := tok.(json.Delim)
	if !ok {
		return tok, nil
	}
	if d == '[' {
		list := []any{}
		for dec.More() {
			v, err := decodeValue(dec)
			if err != nil {
				return nil, err
			}
			list = append(list, v)
		}
		_, err := dec.Token()
		return list, err
	}
	o := &ordered{vals: map[string]any{}}
	for dec.More() {
		k, err := dec.Token()
		if err != nil {
			return nil, err
		}
		v, err := decodeValue(dec)
		if err != nil {
			return nil, err
		}
		o.keys = append(o.keys, k.(string))
		o.vals[k.(string)] = v
	}
	_, err = dec.Token()
	return o, err
}

// indented is v as a golden-master file: JSON with an indent of two, keys
// in order, and a newline at the end, as the Java recorder writes it.
func indented(v any) []byte {
	var out bytes.Buffer
	var walk func(v any, indent string)
	walk = func(v any, indent string) {
		inner := indent + "  "
		switch t := v.(type) {
		case *ordered:
			if len(t.keys) == 0 {
				out.WriteString("{}")
				return
			}
			out.WriteString("{\n")
			for i, k := range t.keys {
				out.WriteString(inner)
				out.Write(jsonText(k))
				out.WriteString(": ")
				walk(t.vals[k], inner)
				if i < len(t.keys)-1 {
					out.WriteByte(',')
				}
				out.WriteByte('\n')
			}
			out.WriteString(indent + "}")
		case []any:
			if len(t) == 0 {
				out.WriteString("[]")
				return
			}
			out.WriteString("[\n")
			for i, e := range t {
				out.WriteString(inner)
				walk(e, inner)
				if i < len(t)-1 {
					out.WriteByte(',')
				}
				out.WriteByte('\n')
			}
			out.WriteString(indent + "]")
		case json.Number:
			out.WriteString(t.String())
		default:
			out.Write(jsonText(t))
		}
	}
	walk(v, "")
	out.WriteByte('\n')
	return out.Bytes()
}

// jsonText is v as JSON, with no HTML escapes.
func jsonText(v any) []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return bytes.TrimSuffix(b.Bytes(), []byte("\n"))
}

// compact is v as JSON on one line, keys in order.
func compact(v any) string {
	var b strings.Builder
	var walk func(v any)
	walk = func(v any) {
		switch t := v.(type) {
		case *ordered:
			b.WriteByte('{')
			for i, k := range t.keys {
				if i > 0 {
					b.WriteByte(',')
				}
				kb, _ := json.Marshal(k)
				b.Write(kb)
				b.WriteByte(':')
				walk(t.vals[k])
			}
			b.WriteByte('}')
		case []any:
			b.WriteByte('[')
			for i, e := range t {
				if i > 0 {
					b.WriteByte(',')
				}
				walk(e)
			}
			b.WriteByte(']')
		case json.Number:
			b.WriteString(t.String())
		default:
			raw, _ := json.Marshal(t)
			b.Write(raw)
		}
	}
	walk(v)
	return b.String()
}

// firstDifference is "" when got equals want, key order included, else the
// first place they differ, as "<path>: <what>".
func firstDifference(got, want any, path string) string {
	short := func(v any) string {
		s := compact(v)
		if len(s) > 80 {
			s = s[:80] + "..."
		}
		return s
	}
	switch w := want.(type) {
	case *ordered:
		g, ok := got.(*ordered)
		if !ok {
			return fmt.Sprintf("%s: got %s, want an object", path, short(got))
		}
		for _, k := range w.keys {
			if _, ok := g.vals[k]; !ok {
				return fmt.Sprintf("%s: the key %q is missing", path, k)
			}
		}
		for _, k := range g.keys {
			if _, ok := w.vals[k]; !ok {
				return fmt.Sprintf("%s: the key %q is not in the recording", path, k)
			}
		}
		for i, k := range w.keys {
			if g.keys[i] != k {
				return fmt.Sprintf("%s: key order: got %v, want %v", path, g.keys, w.keys)
			}
		}
		for _, k := range w.keys {
			if why := firstDifference(g.vals[k], w.vals[k], path+"."+k); why != "" {
				return why
			}
		}
		return ""
	case []any:
		g, ok := got.([]any)
		if !ok {
			return fmt.Sprintf("%s: got %s, want an array", path, short(got))
		}
		if len(g) != len(w) {
			return fmt.Sprintf("%s: %d entries, want %d", path, len(g), len(w))
		}
		for i := range w {
			if why := firstDifference(g[i], w[i], fmt.Sprintf("%s[%d]", path, i)); why != "" {
				return why
			}
		}
		return ""
	}
	if compact(got) != compact(want) {
		return fmt.Sprintf("%s: got %s, want %s", path, short(got), short(want))
	}
	return ""
}

var (
	uuidPattern    = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)
	frozenUUID     = regexp.MustCompile(`^00000000-0000-4000-8000-[0-9a-f]{12}$`)
	instantPattern = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}(:\d{2}(\.\d+)?)?(Z|[+-]\d{2}:\d{2})$`)
)

const frozenInstant = "2026-01-01T00:00:00Z"

// freezer is the Java recorder's Freezer: every distinct UUID becomes
// 00000000-0000-4000-8000-00000000000N, the state's params numbered first
// and sticky to the numbers the committed index holds; every instant becomes
// 2026-01-01T00:00:00Z, unless the state keeps its instants. (The Java
// Freezer also freezes unique tokens; no state of this service has one.)
type freezer struct {
	numbers      map[string]string
	highest      int
	keepInstants bool
}

func frozenID(n int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012x", n) }

func newFreezer(params, committed map[string]string, keepInstants bool) *freezer {
	f := &freezer{numbers: map[string]string{}, keepInstants: keepInstants}
	taken := map[string]bool{}
	for _, k := range sortedKeys(params) {
		raw := uuidPattern.FindAllString(params[k], -1)
		pinned := frozenNumbers(committed[k])
		if len(raw) == 0 || len(raw) != len(pinned) {
			continue
		}
		for i, id := range raw {
			id = strings.ToLower(id)
			if _, ok := f.numbers[id]; ok || taken[frozenID(pinned[i])] {
				continue
			}
			f.numbers[id] = frozenID(pinned[i])
			taken[frozenID(pinned[i])] = true
			f.highest = max(f.highest, pinned[i])
		}
	}
	for _, k := range sortedKeys(params) {
		f.ids(params[k])
	}
	return f
}

// frozenNumbers are the n of each frozen id in a committed value; none when
// any UUID in it is not a frozen id.
func frozenNumbers(committed string) []int {
	var out []int
	for _, id := range uuidPattern.FindAllString(committed, -1) {
		if !frozenUUID.MatchString(id) {
			return nil
		}
		var n int
		if _, err := fmt.Sscanf(id[len(id)-12:], "%x", &n); err != nil || n <= 0 {
			return nil
		}
		out = append(out, n)
	}
	return out
}

// ids replaces every UUID in s with its frozen form.
func (f *freezer) ids(s string) string {
	return uuidPattern.ReplaceAllStringFunc(s, func(id string) string {
		id = strings.ToLower(id)
		if _, ok := f.numbers[id]; !ok {
			f.highest++
			f.numbers[id] = frozenID(f.highest)
		}
		return f.numbers[id]
	})
}

func (f *freezer) freeze(v any) (any, error) {
	switch t := v.(type) {
	case string:
		if instantPattern.MatchString(t) {
			if f.keepInstants {
				return t, nil
			}
			return frozenInstant, nil
		}
		return f.ids(t), nil
	case []any:
		for i := range t {
			e, err := f.freeze(t[i])
			if err != nil {
				return nil, err
			}
			t[i] = e
		}
	case *ordered:
		for _, k := range t.keys {
			if uuidPattern.MatchString(k) {
				return nil, fmt.Errorf("a UUID in the key %q cannot be frozen", k)
			}
			e, err := f.freeze(t.vals[k])
			if err != nil {
				return nil, err
			}
			t.vals[k] = e
		}
	}
	return v, nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
