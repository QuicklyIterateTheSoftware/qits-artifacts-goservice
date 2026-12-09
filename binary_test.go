package main

import (
	"bytes"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

// The built binary, as the image runs it: it refuses to start without its
// settings, serves with them, and stops cleanly on SIGTERM.
func TestTheBinary(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the binary")
	}
	bin := filepath.Join(t.TempDir(), "qits-artifacts-goservice")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	idp, _ := environment(t) // sets the working environment for this process

	// Without settings: exit 1, and the log names what is missing.
	bare := exec.Command(bin)
	bare.Env = []string{"PATH=" + os.Getenv("PATH")}
	out, err := bare.CombinedOutput()
	if err == nil || bare.ProcessState.ExitCode() != 1 || !strings.Contains(string(out), "QITS_RESOURCE_DB_URL") ||
		!strings.Contains(string(out), "QITS_RESOURCE_IDP_CLIENT_ID") || !strings.Contains(string(out), "QITS_DOMAIN") {
		t.Fatalf("the binary without settings: %v\n%s", err, out)
	}

	// With every required setting, but nothing that says where the Java
	// service is or that it is off: exit 1. The same for an origin that the
	// service's own bearer must not go to.
	for _, c := range []struct {
		name string
		set  []string
		// says is what the output must name. Empty: the refusal comes after
		// the log moved to the telemetry endpoint, so only the exit code tells.
		says string
	}{
		{"neither the origin nor the environment name", []string{"QITS_ARTIFACTS_JAVA_ORIGIN=", "QITS_ENVIRONMENT="}, "QITS_ARTIFACTS_JAVA_ORIGIN"},
		{"no origin at all", []string{"QITS_ARTIFACTS_JAVA_ORIGIN=registry.example.com"}, "QITS_ARTIFACTS_JAVA_ORIGIN"},
		{"plain http to a public host", []string{"QITS_ARTIFACTS_JAVA_ORIGIN=http://registry.example.com"}, ""},
		{"https to a host outside the platform", []string{"QITS_ARTIFACTS_JAVA_ORIGIN=https://qits." + testkit.Domain + ".evil.com"}, ""},
	} {
		refused := exec.Command(bin)
		refused.Env = append(os.Environ(), c.set...)
		var out bytes.Buffer
		refused.Stdout, refused.Stderr = &out, &out
		if err := refused.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- refused.Wait() }()
		select {
		case err := <-done:
			if err == nil || refused.ProcessState.ExitCode() != 1 || !strings.Contains(out.String(), c.says) {
				t.Errorf("%s: %v\n%s", c.name, err, out.String())
			}
		case <-time.After(30 * time.Second):
			_ = refused.Process.Kill()
			<-done
			t.Errorf("%s: the binary started", c.name)
		}
	}

	// A free port: the log goes to the telemetry endpoint only, so the
	// binary cannot tell this test where it listens.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listen := l.Addr().String()
	l.Close()
	t.Setenv("QITS_HTTP_ADDR", listen)
	var log bytes.Buffer
	cmd := exec.Command(bin) // inherits the environment set above
	cmd.Stdout, cmd.Stderr = &log, &log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	url := "http://" + listen
	for start := time.Now(); ; time.Sleep(50 * time.Millisecond) {
		if res, err := http.Get(url + "/artifacts/q/health/live"); err == nil {
			res.Body.Close()
			break
		}
		if time.Since(start) > 30*time.Second {
			t.Fatalf("the binary did not start:\n%s", log.String())
		}
	}
	for _, c := range []struct {
		name, method, path, bearer string
		want                       int
	}{
		{"health", "GET", "/artifacts/q/health/ready", "", 200},
		{"no credential", "GET", "/artifacts/maven/maven/a/b/1/b-1.jar", "", 401},
		{"docker's first request", "GET", "/v2/", "", 401},
		{"a family route, nothing stored", "GET", "/artifacts/maven/maven/a/b/1/b-1.jar", idp.Agent(t), 404},
		{"a publish by an agent", "PUT", "/artifacts/npm/npm/x", idp.Agent(t), 403},
		{"a publish by a CI run, with no body", "PUT", "/artifacts/npm/npm/x", idp.CIRun(t), 400},
		{"an admin write by an agent", "POST", "/artifacts/api/gc/sweep", idp.Agent(t), 403},
		{"the seeded repositories", "GET", "/artifacts/api/repositories", idp.Agent(t), 200},
	} {
		res, body := get(t, c.method, url+c.path, c.bearer)
		if res.StatusCode != c.want {
			t.Errorf("%s: %d %s", c.name, res.StatusCode, body)
		}
		if c.path == "/v2/" && !strings.Contains(res.Header.Get("Www-Authenticate"), `Bearer realm="`+url+`/token"`) {
			t.Errorf("/v2/ challenge: %q", res.Header.Values("Www-Authenticate"))
		}
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("the binary ended with %v:\n%s", err, log.String())
		}
	case <-time.After(40 * time.Second):
		t.Errorf("the binary did not stop on SIGTERM:\n%s", log.String())
	}
}
