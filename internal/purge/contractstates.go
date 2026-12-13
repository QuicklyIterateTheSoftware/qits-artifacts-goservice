package purge

import (
	"net"
	"net/http"
	"sync"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/contracts/states"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/settings"
)

// stateMaintenance answers GET /maintenance/api/pins with one pin of a package
// no state publishes: a live qits-maintenance never answers an empty set,
// and the purge refuses one (qits-3832). It is started on the first state
// that needs it and serves for the rest of the process.
var stateMaintenance = sync.OnceValues(func() (string, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /maintenance/api/pins", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"generatedAt":"2100-01-01T00:00:00Z","repositories":[],"pins":[` +
			`{"ecosystem":"maven","name":"com.example:unrelated","version":"1","repository":"elsewhere","manifestPath":"pom.xml","via":null}]}`))
	})
	go func() { _ = http.Serve(listener, mux) }()
	return "http://" + listener.Addr().String() + "/maintenance/api", nil
})

// The provider state of the contract tests in which the purge runs
// (internal/contracts, AGENTS.md "Contract states"). The purge reads the
// maintenance dependency pins first and removes nothing when they are
// unanswered, so the state gets a maintenance that answers: one pin that
// names nothing of the retired application, so the recorded purge removes
// what it always did.
func init() {
	states.After("purge", "an application with published artifacts", func(c *states.Context, _ map[string]string) error {
		base, err := stateMaintenance()
		if err != nil {
			return err
		}
		Configure(c.Deps, func(s *settings.Settings) {
			s.Maintenance.BaseURL = base
			s.Maintenance.Timeout = 2 * time.Second
		})
		return nil
	})
}
