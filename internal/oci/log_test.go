package oci

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/sirupsen/logrus"
)

// Distribution's log lines reach the service's logger: warnings and errors
// only, and not the "error" it logs for every 404.
func TestDistributionLogsThroughTheServiceLogger(t *testing.T) {
	var out bytes.Buffer
	before := bridgeTo.Load()
	bridgeLogs(slog.New(slog.NewTextHandler(&out, nil)))
	defer bridgeTo.Store(before)

	logrus.Info("one line per request")
	logrus.WithField("http.response.status", 404).Error("response completed with error")
	logrus.WithField("http.response.status", 500).Error("response completed with error")
	logrus.WithField("vars.name", "qits/app").Warn("something odd")
	got := out.String()
	if strings.Count(got, "\n") != 2 || !strings.Contains(got, `level=ERROR msg="distribution: response completed with error" http.response.status=500`) ||
		!strings.Contains(got, `level=WARN msg="distribution: something odd" vars.name=qits/app`) {
		t.Fatalf("bridged lines:\n%s", got)
	}
}
