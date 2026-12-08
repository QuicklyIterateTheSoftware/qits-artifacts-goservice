package contracts_test

import (
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/contracts/states"
)

// The contract status: which golden-master operations and pact interactions
// fail, per family, each with one line on why. TestGoldenMasters and
// TestConsumerPacts fill it; with QITS_CONTRACT_STATUS=<file> they write it
// as markdown:
//
//	QITS_CONTRACT_STATUS=$PWD/contract-status.md go test ./internal/contracts/ -run 'TestGoldenMasters|TestConsumerPacts' -count=1
//
// The file holds what the tests of that run saw: run both for the whole
// picture.

// StatusEnv names the file the status is written to.
const StatusEnv = "QITS_CONTRACT_STATUS"

const (
	kindGolden = "golden-master operations"
	kindPact   = "pact interactions"
)

// result is one check: reason is "" when it passed.
type result struct {
	kind, family, name, reason string
}

type statusBook struct {
	mu      sync.Mutex
	results []result
}

var status statusBook

func (s *statusBook) add(r result) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.results = append(s.results, r)
}

// flush logs the counts per family and writes the status file when
// QITS_CONTRACT_STATUS names one.
func (s *statusBook) flush(t *testing.T) {
	t.Helper()
	s.mu.Lock()
	text := render(s.results)
	s.mu.Unlock()
	t.Log("\n" + summaryTable(s.results))
	file := os.Getenv(StatusEnv)
	if file == "" {
		return
	}
	if err := os.WriteFile(file, []byte(text), 0o644); err != nil {
		t.Errorf("writing the contract status: %v", err)
	}
}

type tally struct{ pass, fail int }

func tallies(results []result) (map[string]map[string]*tally, []string) {
	byFamily := map[string]map[string]*tally{}
	for _, r := range results {
		if byFamily[r.family] == nil {
			byFamily[r.family] = map[string]*tally{kindGolden: {}, kindPact: {}}
		}
		c := byFamily[r.family][r.kind]
		if r.reason == "" {
			c.pass++
		} else {
			c.fail++
		}
	}
	return byFamily, sortedKeys(byFamily)
}

// summaryTable is the counts per family, as a markdown table.
func summaryTable(results []result) string {
	byFamily, families := tallies(results)
	var b strings.Builder
	b.WriteString("| Family | Golden masters: pass | fail | Pacts: pass | fail |\n|---|---|---|---|---|\n")
	total := map[string]*tally{kindGolden: {}, kindPact: {}}
	for _, f := range families {
		g, p := byFamily[f][kindGolden], byFamily[f][kindPact]
		fmt.Fprintf(&b, "| %s | %d | %d | %d | %d |\n", f, g.pass, g.fail, p.pass, p.fail)
		total[kindGolden].pass += g.pass
		total[kindGolden].fail += g.fail
		total[kindPact].pass += p.pass
		total[kindPact].fail += p.fail
	}
	fmt.Fprintf(&b, "| **all** | %d | %d | %d | %d |\n", total[kindGolden].pass, total[kindGolden].fail, total[kindPact].pass, total[kindPact].fail)
	return b.String()
}

// render is the whole status file.
func render(results []result) string {
	var b strings.Builder
	b.WriteString("# Contract status of qits-artifacts-goservice\n\n")
	b.WriteString("Written by the contract tests. Do not edit: write it again with\n\n")
	b.WriteString("    cd components/qits-artifacts/qits-artifacts-goservice\n")
	b.WriteString("    " + StatusEnv + "=<this file> go test ./internal/contracts/ -run 'TestGoldenMasters|TestConsumerPacts' -count=1\n\n")
	b.WriteString("Set CGO_LDFLAGS=-L<dir> and LD_LIBRARY_PATH=<dir> for libpact_ffi. QITS_DEPLOYED_PACTS_DIR=<dir> reads\n")
	b.WriteString("the consumers' pacts from a directory; without it the qits CLI fetches them.\n\n")
	b.WriteString("A check belongs to the family that serves its request. A check also fails when the set-up of\n")
	b.WriteString("its state needs another family that is not built yet; the reason then names that family.\n\n")
	b.WriteString("## Counts\n\n")
	b.WriteString(summaryTable(results))

	gaps := states.Gaps()
	b.WriteString("\n## States the HTTP API cannot make\n\n")
	if len(gaps) == 0 {
		b.WriteString("None.\n")
	} else {
		b.WriteString("The default set-up leaves these parts out. The family closes each with `states.After` or\n")
		b.WriteString("`states.Register` in its own package (AGENTS.md, \"Contract states\").\n\n")
		b.WriteString("| Family | State | What is missing |\n|---|---|---|\n")
		for _, g := range gaps {
			fmt.Fprintf(&b, "| %s | %s | %s |\n", g.Family, g.State, cell(g.What))
		}
	}

	_, families := tallies(results)
	sorted := append([]result(nil), results...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].name < sorted[j].name })
	for _, f := range families {
		fmt.Fprintf(&b, "\n## %s\n", f)
		for _, kind := range []string{kindGolden, kindPact} {
			var failed []result
			n := 0
			for _, r := range sorted {
				if r.family != f || r.kind != kind {
					continue
				}
				n++
				if r.reason != "" {
					failed = append(failed, r)
				}
			}
			if n == 0 {
				continue
			}
			fmt.Fprintf(&b, "\n%d of %d %s fail.\n", len(failed), n, kind)
			if len(failed) == 0 {
				continue
			}
			b.WriteString("\n| Check | Reason |\n|---|---|\n")
			for _, r := range failed {
				fmt.Fprintf(&b, "| %s | %s |\n", cell(r.name), cell(r.reason))
			}
		}
	}
	return b.String()
}

// cell is s as the content of a markdown table cell.
func cell(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "|", "\\|"), "\n", " ")
}
