package upstream

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

// A listing call to a Java service that hangs ends after ShortTimeout, and
// the next listing calls are not sent at all for Pause. A call without the
// mark still goes out. An answer ends the pause (review S1).
func TestListingCallsAreShortAndPauseAfterAFailure(t *testing.T) {
	var hang atomic.Bool
	var asked atomic.Int32
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	srv := java(t, func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		if hang.Load() {
			select {
			case <-release:
			case <-r.Context().Done():
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{}`))
	})
	c := newClient(t, srv.URL, nil)
	ctx := Listing(context.Background())
	var v map[string]any

	hang.Store(true)
	at := time.Now()
	err := c.GetJSON(ctx, Service(), "/x", 0, &v)
	if took := time.Since(at); took > ShortTimeout+2*time.Second {
		t.Errorf("the hanging call took %s", took)
	}
	if !errors.Is(err, ErrUnreachable) || !Outage(err) {
		t.Fatalf("a hanging Java service: %v", err)
	}
	before := asked.Load()
	at = time.Now()
	if err := c.GetJSON(ctx, Service(), "/x", 0, &v); !errors.Is(err, ErrUnreachable) || !Outage(err) {
		t.Fatalf("during the pause: %v", err)
	}
	if time.Since(at) > 100*time.Millisecond || asked.Load() != before {
		t.Errorf("a listing call during the pause was sent or waited")
	}

	// A presence check of a publish is always sent, and short too.
	at = time.Now()
	if _, _, err := c.Exists(Bounded(context.Background()), Service(), "/x"); !Outage(err) || asked.Load() != before+1 {
		t.Errorf("a bounded call during the pause: %v, sent %d", err, asked.Load()-before)
	}
	if took := time.Since(at); took > ShortTimeout+2*time.Second {
		t.Errorf("the bounded call took %s", took)
	}

	// The pause ends: the next listing call goes out and its answer counts.
	hang.Store(false)
	c.skipUntil.Store(0)
	if err := c.GetJSON(ctx, Service(), "/x", 0, &v); err != nil {
		t.Fatalf("after the pause: %v", err)
	}
}

func TestOutage(t *testing.T) {
	for _, c := range []struct {
		err  error
		want bool
	}{
		{nil, false},
		{ErrNotFound, false},
		{ErrOff, false},
		{&StatusError{Status: 403, local: true}, false},
		{context.Canceled, false},
		{errors.New("the database is away"), false},
		{&StatusError{Status: 401}, true},
		{&StatusError{Status: 500}, true},
		{ErrUnreachable, true},
		{ErrBroken, true},
		{ErrNoCredential, true},
	} {
		if got := Outage(c.err); got != c.want {
			t.Errorf("Outage(%v) = %v", c.err, got)
		}
	}
}

// Only a failure of the Java service as a whole starts the pause: a 4xx or
// a body that does not parse may come from the path one caller chose, and
// must not switch the next caller to lists of this store alone.
func TestOnlyAWholeOutageStartsThePause(t *testing.T) {
	var status atomic.Int32
	srv := java(t, func(w http.ResponseWriter, r *http.Request) {
		if s := int(status.Load()); s != 0 {
			w.WriteHeader(s)
			return
		}
		if r.URL.Path == "/garbage" {
			w.Write([]byte("<html>"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{}`))
	})
	c := newClient(t, srv.URL, nil)
	ctx := Listing(context.Background())
	var v map[string]any
	for _, s := range []int32{400, 401, 403, 404, 410, 422} {
		status.Store(s)
		_ = c.GetJSON(ctx, Service(), "/caller/chose/this", 0, &v)
		status.Store(0)
		if err := c.GetJSON(ctx, Service(), "/x", 0, &v); err != nil {
			t.Errorf("after a %d for another path, the next listing call: %v", s, err)
		}
	}
	if err := c.GetJSON(ctx, Service(), "/garbage", 0, &v); !Outage(err) {
		t.Fatalf("a body that is no JSON: %v", err)
	}
	if err := c.GetJSON(ctx, Service(), "/x", 0, &v); err != nil {
		t.Errorf("after a broken body for another path, the next listing call: %v", err)
	}
	status.Store(503)
	_ = c.GetJSON(ctx, Service(), "/x", 0, &v)
	status.Store(0)
	if err := c.GetJSON(ctx, Service(), "/x", 0, &v); !errors.Is(err, errSkipped) {
		t.Errorf("after a 503, the next listing call: %v, want it skipped", err)
	}
}
