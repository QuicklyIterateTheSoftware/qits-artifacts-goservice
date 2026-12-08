package gomod

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/config"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

// goldenState is one provider state of the Java service's golden masters.
type goldenState struct {
	Name       string
	Params     struct{ Module, Version string }
	Operations []struct {
		OperationID     string `json:"operationId"`
		Method, Path    string
		ContentType     string
		Body            string
		BodyBase64      string
		Status          int
		File            string
		ResponseHeaders map[string]string
	}
}

// setUp brings the store into a provider state, as the Java ProviderStates do.
func (f *fixture) setUp(state, module, version string) {
	f.t.Helper()
	switch state {
	case "a go module published at a version":
		// As the qits CLI publishes: the .mod, then the .zip of go.mod and one file.
		f.put(at(module, version)+".mod", goMod(module))
		res, body := f.put(at(module, version)+".zip", zipOf(module, version, "go.mod", string(goMod(module)), "contract.go", "package contract\n"))
		if res.StatusCode != 201 {
			f.t.Fatalf("state %q: %d %s", state, res.StatusCode, body)
		}
	case "a go module version with its go.mod published and no zip yet":
		if res, body := f.put(at(module, version)+".mod", goMod(module)); res.StatusCode != 201 {
			f.t.Fatalf("state %q: %d %s", state, res.StatusCode, body)
		}
	case "no go module with the given path":
	default:
		f.t.Fatalf("no provider state %q", state)
	}
}

// The golden masters of the Java service, replayed: every Go module state
// and operation of its index.json, with the recorded bodies and headers.
func TestGoldenMasters(t *testing.T) {
	raw, err := os.ReadFile("testdata/golden-masters/index.json")
	if err != nil {
		t.Fatal(err)
	}
	var index struct{ States []goldenState }
	if err := json.Unmarshal(raw, &index); err != nil || len(index.States) != 3 {
		t.Fatalf("index.json: %d states, %v", len(index.States), err)
	}
	// The masters were recorded with the module prefix qits.localhost.
	f := start(t, testkit.Options{Config: func(c *config.Config) { c.Domain = "localhost" }})
	for _, state := range index.States {
		f.setUp(state.Name, state.Params.Module, state.Params.Version)
		for _, op := range state.Operations {
			path := strings.NewReplacer("{module}", state.Params.Module, "{version}", state.Params.Version).Replace(op.Path)
			bearer, body, headers := f.agent, []byte(nil), []string(nil)
			if op.Method == "PUT" {
				bearer, body, headers = f.ci, []byte(op.Body), []string{"Content-Type", op.ContentType}
				if op.BodyBase64 != "" {
					if body, err = base64.StdEncoding.DecodeString(op.BodyBase64); err != nil {
						t.Fatal(err)
					}
				}
			}
			res, got := f.send(op.Method, f.env.URL+path, bearer, body, headers...)
			if res.StatusCode != op.Status {
				t.Errorf("%s / %s: %d %q, want %d", state.Name, op.OperationID, res.StatusCode, got, op.Status)
			}
			for name, want := range op.ResponseHeaders {
				if res.Header.Get(name) != want {
					t.Errorf("%s / %s: %s is %q, want %q", state.Name, op.OperationID, name, res.Header.Get(name), want)
				}
			}
			if op.File != "" {
				want, err := os.ReadFile(filepath.Join("testdata/golden-masters", op.File))
				if err != nil {
					t.Fatal(err)
				}
				if got != string(want) {
					t.Errorf("%s / %s: body %q, want %q", state.Name, op.OperationID, got, want)
				}
			}
		}
	}
	// After the recorded zip PUT the zipless module is published.
	if res, body := f.get("/go/qits.localhost/contract-zipless-module/@v/list"); res.StatusCode != 200 || body != "v0.21000101.10101\n" {
		t.Errorf("the zipless module after its zip: %d %q", res.StatusCode, body)
	}
}

// The consumer pacts (qits-ci-service, qits-maintenance-service) pin the
// status of @v/list in two states.
func TestConsumerPacts(t *testing.T) {
	raw, err := os.ReadFile("testdata/pacts/go-interactions.json")
	if err != nil {
		t.Fatal(err)
	}
	var pacts struct {
		Interactions []struct {
			Consumer, Description, State, Method, Path string
			Status                                     int
		}
	}
	if err := json.Unmarshal(raw, &pacts); err != nil || len(pacts.Interactions) == 0 {
		t.Fatalf("pacts: %v", err)
	}
	f := start(t, testkit.Options{Config: func(c *config.Config) { c.Domain = "localhost" }})
	f.setUp("a go module published at a version", "qits.localhost/contract-module", "v0.21000101.10101")
	for _, in := range pacts.Interactions {
		if res, body := f.send(in.Method, f.env.URL+in.Path, f.agent, nil); res.StatusCode != in.Status {
			t.Errorf("%s, %s (%s): %d %q, want %d", in.Consumer, in.Description, in.State, res.StatusCode, body, in.Status)
		}
	}
}
