package pins

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"unicode"
)

// Supplied are the pin documents a caller sent in the body of a GC request
// (GcSuppliedPins). Each member is the answer of one pin source, unchanged:
//
//	{"pins": {"deployments":       <body of GET /deployments/api/pins>,
//	          "dependencies":      <body of GET /maintenance/api/pins>,
//	          "workspaceLaunches": <body of GET /workspaces/api/pins>,
//	          "projectLaunches":   <body of GET /projects/api/pins>,
//	          "runnerImages":      <body of GET /system/api/pins>,
//	          "nodeImages":        <the images of the nodes, from nodes-control>,
//	          "baselines":         <body of POST /githost/api/gc/baseline-pins>}}
//
// The first four are required, and one of runnerImages and nodeImages
// (qits-5958); with both, both have to be readable. A nil member is
// a source that did not answer. It is not "nothing is
// pinned": the run then refuses, as it does when a service is out of reach.
//
// Baselines is optional (qits-5380): nil keeps every test baseline, and the
// other types run as before.
// runnerImages carries the images in use on the targets too (qits-5448): their
// tags among its pins, and an optional member "digests" beside them.
//
// Other members of "pins" are ignored: an old orchestrator still sends
// configuredImages, or the "ciDaemon" of the retired qits-ci (qits-3827),
// and neither is a pin source.
type Supplied struct {
	Deployments, Dependencies, WorkspaceLaunches, ProjectLaunches, RunnerImages json.RawMessage
	NodeImages, Baselines                                                       json.RawMessage
}

// The source names of a supplied document in a report.
const suppliedPrefix = "supplied: "

// suppliedOrigin stands where the URL stands in a parser's sentence.
const suppliedOrigin = "the supplied document"

// ParseSupplied reads the body of a GC POST.
//
// Absent, empty, whitespace, JSON null, an object without "pins" or with
// "pins": null give (nil, nil): the service reads four sources over HTTP and
// the run deletes nothing, as none of them names the images in use. A
// "pins" object gives the supplied documents, and then no HTTP read runs.
//
// Anything else is an error. Its text is only the end of the Java sentence,
// what follows "... or absent: ". For malformed JSON it is the Go parser's
// message. The caller answers 400 with the full sentence: a caller that
// meant to supply pins and mistyped them must not get a run that read
// other pins.
func ParseSupplied(body []byte) (*Supplied, error) {
	if len(bytes.TrimFunc(body, unicode.IsSpace)) == 0 {
		return nil, nil
	}
	var whole json.RawMessage
	if err := json.Unmarshal(body, &whole); err != nil {
		return nil, err
	}
	if isNull(whole) {
		return nil, nil
	}
	var envelope map[string]json.RawMessage
	if !isObject(whole) || json.Unmarshal(whole, &envelope) != nil {
		return nil, errors.New("the gc request body must be a JSON object")
	}
	pins, there := envelope["pins"]
	if !there || isNull(pins) {
		return nil, nil
	}
	var members map[string]json.RawMessage
	if !isObject(pins) || json.Unmarshal(pins, &members) != nil {
		return nil, errors.New("'pins' must be an object holding 'deployments', 'dependencies'," +
			" 'workspaceLaunches', 'projectLaunches' and 'runnerImages'")
	}
	member := func(name string) json.RawMessage {
		if raw, ok := members[name]; ok && !isNull(raw) {
			return raw
		}
		return nil
	}
	return &Supplied{
		Deployments:       member("deployments"),
		Dependencies:      member("dependencies"),
		WorkspaceLaunches: member("workspaceLaunches"),
		ProjectLaunches:   member("projectLaunches"),
		RunnerImages:      member("runnerImages"),
		NodeImages:        member("nodeImages"),
		Baselines:         member("baselines"),
	}, nil
}

func isNull(raw json.RawMessage) bool { return strings.TrimSpace(string(raw)) == "null" }

func isObject(raw json.RawMessage) bool {
	return strings.HasPrefix(strings.TrimSpace(string(raw)), "{")
}

// document returns a supplied member parsed, or Java's sentence for a
// member that was not sent.
func (s *Supplied) document(raw json.RawMessage, member string) (any, error) {
	if raw == nil || isNull(raw) {
		return nil, errors.New("no '" + member + "' document was supplied, so this source is unanswered")
	}
	return decode(raw)
}
