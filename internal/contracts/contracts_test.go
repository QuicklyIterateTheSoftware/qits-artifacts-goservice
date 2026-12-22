// Package contracts_test holds this service to the platform's contract
// tooling (qits-integrations-golib contracts), as the Java service holds
// itself:
//
//	TestOpenAPI             docs/openapi.yml against the registered routes
//	TestRoles               who may call each operation of docs/openapi.yml (roles_test.go)
//	TestGoldenMasters       the Java recordings in golden-masters/, replayed (golden_test.go)
//	TestConsumerPacts       the pacts the consumers published for contracts.provider
//	TestOwnPacts            pacts/: this service's own calls (pacts_test.go)
//	TestEveryCallHasAPact   no outbound call without a pact
//	TestEntityDiagram, TestEntityExposure   docs/database/ and docs/entities.json
//
// The provider states are in internal/contracts/states (the registry) and
// in states_*_test.go here (the default set-ups, through the HTTP API). A
// family adds what HTTP cannot do from its own package (AGENTS.md,
// "Contract states").
//
// While families are stubs, TestGoldenMasters and TestConsumerPacts fail.
// Each failure is one sub-test with one line on why, grouped by family, and
// QITS_CONTRACT_STATUS=<file> writes them all down (status_test.go).
//
// The tests link libpact_ffi (CGO): run them with CGO_LDFLAGS=-L<dir> and
// LD_LIBRARY_PATH=<dir> where the library is not in /usr/local/lib.
package contracts_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/pact-foundation/pact-go/v2/models"
	"github.com/pact-foundation/pact-go/v2/provider"
	"gopkg.in/yaml.v3"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/contracts/states"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/families"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/server"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
	"qits.wohlben.eu/qits-integrations-golib/contracts"
)

func TestMain(m *testing.M) {
	contracts.RoleFindingsFail = true
	testkit.Main(m)
}

// TestOpenAPI keeps docs/openapi.yml in step with the routes. The routes the
// Java service leaves out of its document (app.Family.Hidden) are left out
// here too.
func TestOpenAPI(t *testing.T) {
	all := families.All()
	env := testkit.Start(t, testkit.Options{Families: all})
	contracts.CheckOpenAPI(t, contracts.OpenAPIOptions{Register: func(m contracts.Mux) {
		env.Register(app.Documented(app.Mux(m), server.Hidden(all)...))
	}})
}

// TestEveryStateHasASetUp: every state the golden masters name can be set
// up, as the Java ProviderStateCoverageTest holds.
func TestEveryStateHasASetUp(t *testing.T) {
	known := map[string]bool{}
	for _, name := range states.Names() {
		known[name] = true
	}
	for _, state := range readGoldenIndex(t).States {
		if !known[state.Name] {
			t.Errorf("no provider state %q: add its default set-up (states_*_test.go)", state.Name)
		}
	}
}

// operationFamilies maps each operationId of docs/openapi.yml to the family
// that serves it.
func operationFamilies(t *testing.T) map[string]string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(contracts.RepositoryRoot("."), contracts.OpenAPIFile))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Paths map[string]map[string]yaml.Node `yaml:"paths"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for path, verbs := range doc.Paths {
		for verb, node := range verbs {
			var op struct {
				OperationID string `yaml:"operationId"`
			}
			if node.Decode(&op) == nil && op.OperationID != "" {
				out[op.OperationID] = states.FamilyOf(strings.ToUpper(verb), path)
			}
		}
	}
	return out
}

// TestConsumerPacts verifies the pacts the consumers PUBLISHED for the
// provider .config/qits/release.yml names: every deployed and rollback
// version of each consumer, fetched with the qits CLI (or read from
// QITS_DEPLOYED_PACTS_DIR). That provider is this repository,
// qits-artifacts-goservice, since the Java qits-artifacts-service was retired
// (qits-3560).
//
// One sub-test per interaction, grouped by the family that serves it:
//
//	go test ./internal/contracts/ -run 'TestConsumerPacts/docs' -v
func TestConsumerPacts(t *testing.T) {
	root := contracts.RepositoryRoot(".")
	decl, err := contracts.ReadDeclaration(root)
	if err != nil {
		t.Fatal(err)
	}
	if !decl.ProviderDeclared {
		t.Fatalf("%s declares no contracts.provider", contracts.ReleaseConfig)
	}
	deployed := os.Getenv(contracts.DeployedPactsDirEnv)
	if deployed == "" {
		deployed = contracts.FetchDeployedPacts(t, decl.Provider)
	}
	files, err := contracts.FindPacts(decl.Provider, nil, deployed)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatalf("no consumer pact against %s in %s", decl.Provider, deployed)
	}

	// Which operations the pacts call, by family. An interaction must name
	// its operation and what triggers it, as the Java verifier demands.
	families := operationFamilies(t)
	byFamily := map[string][]string{}
	seen := map[string]bool{}
	for _, file := range files {
		pact, err := contracts.ReadPact(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, i := range pact.Interactions {
			var refs struct {
				Comments struct {
					References map[string]json.RawMessage `json:"references"`
				} `json:"comments"`
			}
			_ = json.Unmarshal(i.Raw, &refs)
			if i.OperationID == "" || refs.Comments.References["qits-trigger"] == nil {
				t.Errorf("%s: the interaction %q names no qits-call operationId or no qits-trigger", filepath.Base(file), i.Description)
				continue
			}
			family, ok := families[i.OperationID]
			if !ok {
				family = "unknown"
				t.Errorf("%s: the interaction %q calls %s, which docs/openapi.yml does not have", filepath.Base(file), i.Description, i.OperationID)
			}
			if !seen[i.OperationID] {
				seen[i.OperationID] = true
				byFamily[family] = append(byFamily[family], i.OperationID)
			}
		}
	}

	p := newFront(t)
	// The verifier waits contracts.DefaultRequestTimeout at most for a state
	// (60 s from the qits-integrations-golib release carrying qits-4392;
	// pact-go's 10 s before it). The first one starts the embedded Postgres,
	// which can take longer, so it starts here.
	if _, err := p.setUp("a store with nothing published"); err != nil {
		t.Logf("warming up: %v", err)
	}
	index := readGoldenIndex(t)
	handlers := models.StateHandlers{}
	for _, state := range index.States {
		handlers[state.Name] = func(setUp bool, _ models.ProviderState) (models.ProviderStateResponse, error) {
			if !setUp {
				return nil, nil
			}
			// A failed set-up is kept by the front and reported below.
			params, _ := p.setUp(state.Name)
			out := models.ProviderStateResponse{}
			for k, v := range params {
				out[k] = v
			}
			// The params go back even when the set-up failed: the request
			// is then still made, and the status file can say what the
			// service answers.
			return out, nil
		}
	}
	request := provider.VerifyRequest{
		ProviderBaseURL: p.url,
		StateHandlers:   handlers,
		RequestFilter: func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				p.authorize(r, callerConsumer)
				next.ServeHTTP(w, r)
			})
		},
	}
	// One report for the whole run: every family's call appends to it.
	reportDir := filepath.Join(root, contracts.ReportSubdir)
	_ = os.Remove(filepath.Join(reportDir, contracts.ReportFile(decl.Provider)))

	total := 0
	for _, family := range sortedKeys(byFamily) {
		t.Run(family, func(t *testing.T) {
			var mu sync.Mutex
			executions := contracts.VerifyWith(t, contracts.Options{
				Provider: decl.Provider, Request: request, DeployedPactsDir: deployed, Required: true,
				ReportDir: reportDir, Operations: byFamily[family],
			}, func(t *testing.T, request provider.VerifyRequest) error {
				mu.Lock()
				defer mu.Unlock()
				p.forget()
				err := provider.NewVerifier().VerifyProvider(t, request)
				reason := ""
				if err != nil || t.Failed() {
					reason = pactReason(p, request.PactFiles, err)
				}
				if _, setupErr := p.seenLast(); reason == "" && setupErr != nil {
					// The verifier passed although the state was not made.
					reason = setupReason(setupErr)
					err = errors.New(reason)
				}
				status.add(result{kind: kindPact, family: family, name: strings.TrimPrefix(t.Name(), "TestConsumerPacts/"+family+"/"), reason: reason})
				if reason != "" {
					return errors.New(reason)
				}
				return err
			})
			total += len(executions)
		})
	}
	t.Logf("%d interactions verified", total)
	status.flush(t)
}

// pactReason is one line on why the verifier refused an interaction, from
// what the service answered and what the pact wants.
func pactReason(p *front, pactFiles []string, verifierErr error) string {
	last, setupErr := p.seenLast()
	if setupErr != nil {
		return setupReason(setupErr)
	}
	if last == nil {
		return "no request reached the service: " + oneLine(fmt.Sprint(verifierErr))
	}
	if last.status == http.StatusNotImplemented {
		return "stub (501)"
	}
	var pact struct {
		Interactions []struct {
			Response struct {
				Status        int                 `json:"status"`
				Headers       map[string][]string `json:"headers"`
				MatchingRules struct {
					Header map[string]struct {
						Matchers []struct {
							Match string `json:"match"`
							Regex string `json:"regex"`
						} `json:"matchers"`
					} `json:"header"`
				} `json:"matchingRules"`
			} `json:"response"`
		} `json:"interactions"`
	}
	if len(pactFiles) == 1 {
		if raw, err := os.ReadFile(pactFiles[0]); err == nil {
			_ = json.Unmarshal(raw, &pact)
		}
	}
	if len(pact.Interactions) != 1 {
		return "the verifier refused it: " + oneLine(fmt.Sprint(verifierErr))
	}
	want := pact.Interactions[0].Response
	if want.Status != 0 && last.status != want.Status {
		return fmt.Sprintf("status %d, want %d", last.status, want.Status)
	}
	for _, name := range sortedKeys(want.Headers) {
		got := last.header.Get(name)
		ok := got == strings.Join(want.Headers[name], ", ")
		for _, m := range want.MatchingRules.Header[name].Matchers {
			if m.Match == "regex" {
				re, err := regexp.Compile(m.Regex)
				ok = err == nil && re.MatchString(got)
			}
		}
		if !ok {
			return fmt.Sprintf("header %s differs: got %q, want %q", name, got, strings.Join(want.Headers[name], ", "))
		}
	}
	return "body differs (run this sub-test with -v for the verifier's report)"
}
