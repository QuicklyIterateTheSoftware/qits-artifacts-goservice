package testkit_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// A test may write rows as soon as Start returns, so no family's start work
// may still run then (qits-4761).
func TestStartWaitsForTheStartWork(t *testing.T) {
	var over atomic.Bool
	slow := app.Family{Name: "slow", Register: func(app.Mux, *app.Deps) {}, Start: func(_ context.Context, d *app.Deps) error {
		done := d.StartWork()
		go func() {
			defer done()
			time.Sleep(50 * time.Millisecond)
			over.Store(true)
		}()
		return nil
	}}
	testkit.Start(t, testkit.Options{Families: []app.Family{slow}})
	if !over.Load() {
		t.Fatal("Start returned while the family's start work was running")
	}
}
