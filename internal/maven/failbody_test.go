package maven

import (
	"errors"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
)

// A 500 tells the client what failed, never the cause: no database error,
// no volume path (review L6).
func TestA500KeepsTheCauseInTheLog(t *testing.T) {
	h := &handler{d: &app.Deps{Log: slog.New(slog.NewTextHandler(io.Discard, nil))}}
	rec := httptest.NewRecorder()
	h.fail(rec, httptest.NewRequest("GET", "/", nil), "read of g/a/1/a-1.jar", errors.New(`open /data/maven/maven/g/a/1/a-1.jar: ERROR: relation "maven_file" (SQLSTATE 42P01)`))
	body := rec.Body.String()
	if rec.Code != 500 || !strings.HasPrefix(body, "internal maven repository error: ") || strings.Contains(body, "/data") || strings.Contains(body, "SQLSTATE") {
		t.Errorf("%d %q", rec.Code, body)
	}
}
