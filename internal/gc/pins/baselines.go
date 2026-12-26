package pins

import (
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"time"
)

// Baselines is the git host's answer to POST /githost/api/gc/baseline-pins
// (qits-5380):
//
//	{"generatedAt": "...", "refs": <count>, "blobs": ["<sha256 hex>", ...]}
//
// It guards ci-baselines alone. So a bad one is no failure of the run: it is
// in Problem, and only that type refuses.
type Baselines struct {
	// At is when the git host made its answer. A reference that reached a
	// branch later is not in it.
	At time.Time
	// Refs is how many branches and kept tags were read. For the report only.
	Refs int64
	// Blobs are the SHA-256 of the named blobs, 64 lower-case hex digits.
	Blobs Set
	// Problem is why the answer cannot be used; "" when it can.
	Problem string
}

var sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)

func parseBaselines(raw json.RawMessage) (*Baselines, error) {
	var doc struct {
		GeneratedAt *time.Time `json:"generatedAt"`
		Refs        int64      `json:"refs"`
		Blobs       *[]*string `json:"blobs"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, errors.New("the supplied document is not what POST /githost/api/gc/baseline-pins answers: " + err.Error())
	}
	if doc.Blobs == nil {
		return nil, errors.New("the supplied document has no 'blobs' array")
	}
	if doc.GeneratedAt == nil {
		return nil, errors.New("the supplied document has no 'generatedAt'")
	}
	b := &Baselines{At: *doc.GeneratedAt, Refs: doc.Refs, Blobs: make(Set, len(*doc.Blobs))}
	for i, id := range *doc.Blobs {
		if id == nil || !sha256Hex.MatchString(*id) {
			return nil, errors.New("'blobs' entry " + strconv.Itoa(i) + " of the supplied document is not a SHA-256 of 64 lower-case hex digits")
		}
		b.Blobs.Add(*id)
	}
	return b, nil
}

// readBaselines adds the baselines and their source to p. The source lists no
// keeps: thousands of hashes in every report help nobody.
func (r *Reader) readBaselines(p *Pins, raw json.RawMessage) {
	started := r.clock()
	entry := Source{Source: suppliedPrefix + serviceGithost, ReadAt: started, Keeps: []string{}}
	b, err := parseBaselines(raw)
	if err != nil {
		b = &Baselines{Problem: err.Error()}
		entry.Outcome = entry.Source + " baseline pins: " + b.Problem
	} else {
		entry.Answered, entry.PinCount = true, len(b.Blobs)
		entry.Outcome = count(len(b.Blobs)) + " test baselines named on " + strconv.FormatInt(b.Refs, 10) + " branches and kept tags"
	}
	p.Baselines = b
	entry.TookMillis = r.clock().Sub(started).Milliseconds()
	p.Sources = append(p.Sources, entry)
}
