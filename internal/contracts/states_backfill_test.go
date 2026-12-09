package contracts_test

import (
	"encoding/json"
	"fmt"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/backfill"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/contracts/states"
)

// The backfill states (internal/backfill). The Java service has no such
// API, so these states and their golden masters are this service's own:
// TestGoldenMasters records them under QITS_GOLDEN_UPDATE=true.
//
// The upstream is on: a second service stands in for the old Java store
// (stOldStores). It holds three versions of contract-daemon. The GC keeps
// the newest two by rule; the oldest is old and no pin names it, so the
// backfill leaves it. The run gets the GC's pins (fxGcPins), which name
// nothing of the store.

const (
	stBackfillDone    = "a backfill run that copied everything the GC keeps"
	stBackfillStopped = "a backfill run stopped on a version the old store refused"

	stBackfillPath = "/artifacts/api/migration/backfill"
	// stBackfillWait is how long a set-up waits for a run to end.
	stBackfillWait = 2 * time.Minute
)

// stOldDaemons publishes the three versions of contract-daemon on the old store.
func stOldDaemons(old *states.Context) error {
	if err := stContractDaemon(old, stDaemonCondemnedVersion, stDaemonCondemnedTime); err != nil {
		return err
	}
	return stTwoDaemonVersions(old)
}

func init() {
	stOldStores[stBackfillDone] = stOldStore{seed: stOldDaemons}
	stRegister(stBackfillDone, stNoParams, func(c *states.Context) error {
		return stBackfillRun(c, "done")
	})

	// The old store answers 500 for the older kept version, so the run
	// stops with one failed item. Then the state holds the run's lock, as
	// a second process that works on the run: a POST that continues it
	// answers with the run as it is, and nothing moves it after.
	stOldStores[stBackfillStopped] = stOldStore{seed: stOldDaemons,
		refuse: "/artifacts/daemons/" + stDaemon + "/" + stDaemonOlderVersion}
	stRegister(stBackfillStopped, stNoParams, func(c *states.Context) error {
		if err := stBackfillRun(c, "stopped"); err != nil {
			return err
		}
		return stHoldBackfillLock(c)
	})
}

// stBackfillRun starts a run with the GC's pins, waits until the service's
// own worker ends it, and wants it to end in the state given.
func stBackfillRun(c *states.Context, want string) error {
	if err := stExpect(c, states.Request{Method: "POST", Path: stBackfillPath, Role: app.RoleAdmin,
		ContentType: "application/json", Body: []byte(fxGcPins)}, 202); err != nil {
		return err
	}
	deadline := time.Now().Add(stBackfillWait)
	for {
		body, err := c.Expect(states.Request{Method: "GET", Path: stBackfillPath, Role: app.RoleAdmin}, 200)
		if err != nil {
			return err
		}
		var report struct {
			Run *struct {
				State string `json:"state"`
				Note  string `json:"note"`
			} `json:"run"`
		}
		if err := json.Unmarshal(body, &report); err != nil {
			return fmt.Errorf("the backfill report is not JSON: %w", err)
		}
		if report.Run == nil {
			return fmt.Errorf("the backfill report has no run: %s", body)
		}
		if report.Run.State != "running" {
			if report.Run.State != want {
				return fmt.Errorf("the backfill run ended %s, want %s: %s", report.Run.State, want, report.Run.Note)
			}
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the backfill run did not end in %s", stBackfillWait)
		}
		select {
		case <-c.Ctx.Done():
			return c.Ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// stHoldBackfillLock takes the run's advisory lock until the state is left.
// The service's worker then never works on the run.
func stHoldBackfillLock(c *states.Context) error {
	pool, ok := c.Deps.DB.(app.Acquirer)
	if !ok {
		return fmt.Errorf("the database cannot hand out a connection for the run lock")
	}
	// The worker lets go of the lock just after it ends the run.
	var release func()
	for try := 0; ; try++ {
		r, got, err := app.Lock(c.Ctx, pool, backfill.LockName)
		if err != nil {
			return err
		}
		if got {
			release = r
			break
		}
		if try == 100 {
			return fmt.Errorf("the backfill run lock stays taken")
		}
		time.Sleep(20 * time.Millisecond)
	}
	go func() {
		<-c.Ctx.Done()
		release()
	}()
	return nil
}
