package contracts_test

import (
	"qits.wohlben.eu/qits-artifacts-goservice/internal/contracts/states"
)

// The helpers that every states_<family>_test.go file uses.
//
// The set-ups are a port of ProviderStates.java of qits-artifacts-service.
// Each one seeds through the HTTP API only. What the Java class seeds with
// SQL or a bean, and HTTP cannot do, is recorded with states.NeedsFamily.

// The ten repositories that the service seeds at start.
const (
	stRepoScreenshots = "ci-screenshots"
	stRepoBaselines   = "ci-baselines"
	stRepoImages      = "qits"
	stRepoNpm         = "npm"
	stRepoMaven       = "maven"
	stRepoDaemons     = "daemons"
	stRepoDocs        = "docs"
	stRepoSboms       = "sboms"
	stRepoGo          = "go"
)

// The roles for requests that do not publish.
const (
	stRoleAdmin = "qits:admin"
)

// stParams has the params function of every state. The fixture tests read
// it to compare the params with golden-masters/index.json without a service.
var stParams = map[string]func() map[string]string{}

// stRegister registers the default set-up of a state: seed runs on the
// fresh service, then the state returns params(). A nil seed seeds nothing.
func stRegister(name string, params func() map[string]string, seed func(c *states.Context) error) {
	if _, twice := stParams[name]; twice {
		panic("contracts: two set-ups of " + name)
	}
	stParams[name] = params
	states.Default(name, func(c *states.Context) (map[string]string, error) {
		p := params()
		if seed != nil {
			if err := seed(c); err != nil {
				return p, err
			}
		}
		return p, nil
	})
}

// stNoParams is the params function of a state without params.
func stNoParams() map[string]string { return map[string]string{} }

// stExpect sends one set-up request. It returns the error of Expect
// unchanged, because the test report reads the *states.StepError.
func stExpect(c *states.Context, r states.Request, want int) error {
	_, err := c.Expect(r, want)
	return err
}

// stAll runs the steps in order and stops at the first error.
func stAll(c *states.Context, steps ...func(c *states.Context) error) error {
	for _, step := range steps {
		if err := step(c); err != nil {
			return err
		}
	}
	return nil
}
