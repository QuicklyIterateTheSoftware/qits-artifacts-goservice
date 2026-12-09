package testkit

import (
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
)

// Outages are the ways FailingJava fails, besides "ok":
// "reset" closes the connection, "500", "401" and "403" answer that status,
// "html" answers 200 with a login page, "hang" never answers.
var Outages = []string{"reset", "500", "401", "403", "html", "hang"}

// FailingJava is a Java service that fails in one of the Outages ways, or
// passes each request to OK in mode "ok" (404 when OK is nil).
type FailingJava struct {
	OK      http.Handler
	mode    atomic.Value
	release chan struct{}
	once    sync.Once
}

// NewFailingJava starts in mode "ok". A hanging request ends with the test.
func NewFailingJava(t *testing.T, ok http.Handler) *FailingJava {
	j := &FailingJava{OK: ok, release: make(chan struct{})}
	j.mode.Store("ok")
	t.Cleanup(func() { j.once.Do(func() { close(j.release) }) })
	return j
}

// Set switches the mode.
func (j *FailingJava) Set(mode string) { j.mode.Store(mode) }

func (j *FailingJava) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch j.mode.Load().(string) {
	case "reset":
		if c, _, err := w.(http.Hijacker).Hijack(); err == nil {
			c.Close()
		}
	case "500":
		w.WriteHeader(http.StatusInternalServerError)
	case "401":
		w.WriteHeader(http.StatusUnauthorized)
	case "403":
		w.WriteHeader(http.StatusForbidden)
	case "html":
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html>login page</html>"))
	case "hang":
		select {
		case <-j.release:
		case <-r.Context().Done():
		}
	default:
		if j.OK == nil {
			http.NotFound(w, r)
			return
		}
		j.OK.ServeHTTP(w, r)
	}
}
