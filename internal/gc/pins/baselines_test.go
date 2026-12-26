package pins

import (
	"context"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/settings"
)

func readWith(t *testing.T, baselines string) *Pins {
	t.Helper()
	member := ""
	if baselines != "" {
		member = `,"baselines":` + baselines
	}
	s, err := ParseSupplied([]byte(`{"pins":{"deployments":{"pins":[{"applicationName":"a","shas":["1"]}]}` + member + `}}`))
	if err != nil {
		t.Fatal(err)
	}
	return NewReader(&app.Deps{}, settings.Defaults("example.test")).Read(context.Background(), s)
}

func TestTheBaselinesAreOptional(t *testing.T) {
	for _, member := range []string{"", "null"} {
		p := readWith(t, member)
		if p.Baselines != nil || len(p.Sources) != 5 || strings.Contains(p.WhyIncomplete(), "baseline") {
			t.Errorf("%q: %+v, %d sources, %s", member, p.Baselines, len(p.Sources), p.WhyIncomplete())
		}
	}
}

func TestTheBaselinesAreRead(t *testing.T) {
	a, b := strings.Repeat("a", 64), strings.Repeat("0", 64)
	p := readWith(t, `{"generatedAt":"2026-12-26T12:00:00Z","refs":7,"blobs":["`+a+`","`+b+`","`+a+`"],"later":1}`)
	got := p.Baselines
	if got == nil || got.Problem != "" || got.Refs != 7 || len(got.Blobs) != 2 || !got.Blobs.Has(a) || !got.Blobs.Has(b) ||
		!got.At.Equal(time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)) {
		t.Fatalf("%+v", got)
	}
	source := p.Sources[5]
	if source.Source != "supplied: qits-githost" || !source.Answered || source.PinCount != 2 || source.Keeps == nil || len(source.Keeps) != 0 ||
		source.Outcome != "2 test baselines named on 7 branches and kept tags" {
		t.Errorf("source: %+v", source)
	}
	// Empty is an answer here; the strategy judges it against the store.
	if p := readWith(t, `{"generatedAt":"2026-12-26T12:00:00Z","refs":0,"blobs":[]}`); p.Baselines.Problem != "" || len(p.Baselines.Blobs) != 0 {
		t.Errorf("empty: %+v", p.Baselines)
	}
}

func TestABadBaselinesAnswerIsAProblemOfThatTypeOnly(t *testing.T) {
	good := strings.Repeat("a", 64)
	for name, c := range map[string]struct{ doc, want string }{
		"not an object":    {`"x"`, "is not what POST /githost/api/gc/baseline-pins answers"},
		"an array":         {`[]`, "is not what POST /githost/api/gc/baseline-pins answers"},
		"blobs missing":    {`{"generatedAt":"2026-12-26T12:00:00Z","refs":1}`, "no 'blobs' array"},
		"blobs null":       {`{"generatedAt":"2026-12-26T12:00:00Z","refs":1,"blobs":null}`, "no 'blobs' array"},
		"blobs no array":   {`{"generatedAt":"2026-12-26T12:00:00Z","refs":1,"blobs":3}`, "is not what"},
		"a number":         {`{"generatedAt":"2026-12-26T12:00:00Z","refs":1,"blobs":[3]}`, "is not what"},
		"no time":          {`{"refs":1,"blobs":["` + good + `"]}`, "no 'generatedAt'"},
		"a broken time":    {`{"generatedAt":"yesterday","refs":1,"blobs":["` + good + `"]}`, "is not what"},
		"a null hash":      {`{"generatedAt":"2026-12-26T12:00:00Z","refs":1,"blobs":["` + good + `",null]}`, "entry 1 of the supplied document is not a SHA-256"},
		"too short":        {`{"generatedAt":"2026-12-26T12:00:00Z","refs":1,"blobs":["abc"]}`, "entry 0"},
		"upper case":       {`{"generatedAt":"2026-12-26T12:00:00Z","refs":1,"blobs":["` + strings.ToUpper(good) + `"]}`, "entry 0"},
		"with its prefix":  {`{"generatedAt":"2026-12-26T12:00:00Z","refs":1,"blobs":["sha256:` + good + `"]}`, "entry 0"},
		"a trailing break": {`{"generatedAt":"2026-12-26T12:00:00Z","refs":1,"blobs":["` + good + `\n"]}`, "entry 0"},
	} {
		p := readWith(t, c.doc)
		if p.Baselines == nil || !strings.Contains(p.Baselines.Problem, c.want) || len(p.Baselines.Blobs) != 0 {
			t.Errorf("%s: %+v", name, p.Baselines)
		}
		if source := p.Sources[5]; source.Answered || !strings.Contains(source.Outcome, c.want) {
			t.Errorf("%s: source %+v", name, source)
		}
		if strings.Contains(p.WhyIncomplete(), "baseline") {
			t.Errorf("%s: it stops the whole run: %s", name, p.WhyIncomplete())
		}
	}
}
