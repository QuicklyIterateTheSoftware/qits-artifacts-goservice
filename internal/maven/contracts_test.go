package maven_test

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"
)

// The provider states of the Java service's contracts that touch the Maven
// wire. A state that says something is published is set up through the wire.
func (s *service) state(name string, params map[string]string) {
	s.t.Helper()
	base := params["groupPath"] + "/" + params["artifact"] + "/" + params["version"] + "/" + params["artifact"] + "-" + params["version"]
	switch name {
	case "a maven artifact published at a version":
		s.mustPut(base+".pom", pom(strings.ReplaceAll(params["groupPath"], "/", "."), params["artifact"], params["version"]))
	case "a maven jar published at a version":
		s.mustPut(base+".jar", "contract jar "+params["version"]+"\n")
	case "no maven artifact published at the version", "no maven jar published at the version":
	default:
		s.t.Fatalf("unknown provider state %q", name)
	}
}

var placeholder = regexp.MustCompile(`\{([A-Za-z]+)\}|\$\{([A-Za-z]+)\}`)

func fill(template string, params map[string]string) string {
	return placeholder.ReplaceAllStringFunc(template, func(m string) string {
		return params[strings.Trim(m, "${}")]
	})
}

// The golden masters of the Java service, replayed: every recorded answer
// of the Maven wire, with its status and its recorded headers.
func TestGoldenMasters(t *testing.T) {
	raw, err := os.ReadFile("testdata/golden-masters.json")
	if err != nil {
		t.Fatal(err)
	}
	var masters struct {
		Operations []struct {
			State           string
			Params          map[string]string
			OperationID     string `json:"operationId"`
			Method, Path    string
			Status          int
			ResponseHeaders map[string]string
			ContentType     string
			Body            string
		}
	}
	if err := json.Unmarshal(raw, &masters); err != nil {
		t.Fatal(err)
	}
	if len(masters.Operations) != 8 {
		t.Fatalf("%d operations", len(masters.Operations))
	}
	for _, op := range masters.Operations {
		t.Run(op.OperationID+"/"+op.State, func(t *testing.T) {
			s := start(t, nil, nil)
			s.state(op.State, op.Params)
			bearer, body := s.agent, []byte(nil)
			var headers []string
			if op.Method == "PUT" {
				bearer, body, headers = s.ci, []byte(op.Body), []string{"Content-Type: " + op.ContentType}
			}
			res, text := s.send(op.Method, fill(op.Path, op.Params), bearer, body, headers...)
			if res.StatusCode != op.Status {
				t.Fatalf("%s %s: %d %s, want %d", op.Method, fill(op.Path, op.Params), res.StatusCode, text, op.Status)
			}
			for name, want := range op.ResponseHeaders {
				if got := res.Header.Get(name); got != want {
					t.Errorf("%s: %q, want %q", name, got, want)
				}
			}
		})
	}
}

// The consumer pacts against the Java service, replayed for the Maven
// wire: the request each consumer makes, in the state it names, gets the
// status and the headers it expects.
func TestConsumerPacts(t *testing.T) {
	raw, err := os.ReadFile("testdata/consumer-pacts.json")
	if err != nil {
		t.Fatal(err)
	}
	var pacts struct {
		Interactions []struct {
			Consumer, Description string
			States                []struct {
				Name   string
				Params map[string]string
			}
			Request struct {
				Method, Path string
				Headers      map[string][]string
				Body         *struct {
					Content string
					Encoded any
				}
			}
			Response struct {
				Status        int
				Headers       map[string][]string
				MatchingRules struct {
					Header map[string]struct {
						Matchers []struct{ Match, Regex string }
					}
				}
			}
		}
	}
	if err := json.Unmarshal(raw, &pacts); err != nil {
		t.Fatal(err)
	}
	if len(pacts.Interactions) != 17 {
		t.Fatalf("%d interactions", len(pacts.Interactions))
	}
	for _, in := range pacts.Interactions {
		t.Run(in.Consumer+"/"+in.Description+"/"+in.States[0].Name, func(t *testing.T) {
			s := start(t, nil, nil)
			for _, state := range in.States {
				s.state(state.Name, state.Params)
			}
			bearer, body := s.agent, []byte(nil)
			var headers []string
			if in.Request.Body != nil {
				body = []byte(in.Request.Body.Content)
				if in.Request.Body.Encoded == "base64" {
					if body, err = base64.StdEncoding.DecodeString(in.Request.Body.Content); err != nil {
						t.Fatal(err)
					}
				}
			}
			if in.Request.Method == "PUT" {
				bearer = s.ci
			}
			for name, values := range in.Request.Headers {
				headers = append(headers, name+": "+values[0])
			}
			res, text := s.send(in.Request.Method, in.Request.Path, bearer, body, headers...)
			if res.StatusCode != in.Response.Status {
				t.Fatalf("%s %s: %d %s, want %d", in.Request.Method, in.Request.Path, res.StatusCode, text, in.Response.Status)
			}
			for name, values := range in.Response.Headers {
				got := res.Header.Get(name)
				if rule, ok := in.Response.MatchingRules.Header[name]; ok {
					for _, m := range rule.Matchers {
						if m.Match == "regex" && !regexp.MustCompile(m.Regex).MatchString(got) {
							t.Errorf("%s: %q does not match %s", name, got, m.Regex)
						}
					}
				} else if got != values[0] {
					t.Errorf("%s: %q, want %q", name, got, values[0])
				}
			}
		})
	}
}
