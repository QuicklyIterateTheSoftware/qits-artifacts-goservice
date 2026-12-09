package main

import (
	"bytes"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
	"qits.wohlben.eu/qits-integrations-golib/pgtest"
)

// A start that fails after the telemetry setup still says why on stderr:
// that is all `docker service logs` shows (review B1).
func TestTheBinaryNamesAFailedStartOnStderr(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the binary")
	}
	bin := filepath.Join(t.TempDir(), "qits-artifacts-goservice")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		set  func(t *testing.T) map[string]string
		says string
	}{
		{"a migration error", func(t *testing.T) map[string]string {
			return map[string]string{"QITS_RESOURCE_DB_URL": schema(t, "create table repository (x int)")}
		}, "repository"},
		{"a database that does not exist", func(t *testing.T) map[string]string {
			return map[string]string{"QITS_RESOURCE_DB_URL": strings.Replace(pgtest.DSN(t), "/postgres?", "/no_such_db?", 1)}
		}, "no_such_db"},
		{"a port in use", func(*testing.T) map[string]string { return map[string]string{"QITS_HTTP_ADDR": busy.Addr().String()} }, "address already in use"},
		{"a volume below a file", func(*testing.T) map[string]string {
			return map[string]string{"QITS_ARTIFACTS_DATA_DIR": filepath.Join(file, "data")}
		}, "not a directory"},
		{"a Java origin with a path", func(*testing.T) map[string]string {
			return map[string]string{"QITS_ARTIFACTS_JAVA_ORIGIN": "https://registry-java.qits." + testkit.Domain + "/artifacts"}
		}, "only scheme://host"},
	} {
		t.Run(c.name, func(t *testing.T) {
			environment(t)
			for k, v := range c.set(t) {
				t.Setenv(k, v)
			}
			cmd := exec.Command(bin)
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			select {
			case <-done:
			case <-time.After(40 * time.Second):
				_ = cmd.Process.Kill()
				<-done
				t.Fatalf("still running after 40 s: %s", stderr.String())
			}
			if code := cmd.ProcessState.ExitCode(); code != 1 {
				t.Errorf("exit %d", code)
			}
			if out := stderr.String(); !strings.Contains(out, "stopped") || !strings.Contains(out, c.says) {
				t.Errorf("stderr does not name the cause %q: %q (stdout %q)", c.says, out, stdout.String())
			}
		})
	}
}

// Without a telemetry endpoint every record goes to stderr; with one,
// warnings and errors go to stderr too.
func TestTheLogReachesStderr(t *testing.T) {
	var without, with bytes.Buffer
	for _, l := range []*slog.Logger{newLogger("x", false, &without), newLogger("x", true, &with)} {
		l.Info("an info line")
		l.Warn("a warning line")
	}
	if s := without.String(); !strings.Contains(s, "an info line") || !strings.Contains(s, "a warning line") {
		t.Errorf("without an endpoint: %q", s)
	}
	if s := with.String(); strings.Contains(s, "an info line") || !strings.Contains(s, "a warning line") {
		t.Errorf("with an endpoint: %q", s)
	}
}
