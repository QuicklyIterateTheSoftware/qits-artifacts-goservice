package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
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

	// environment has it bind port 0; it says on stderr where it listens.
	cmd := exec.Command(bin) // inherits the environment set above
	log := &addressLog{address: make(chan string, 1)}
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var url string
	select {
	case address := <-log.address:
		url = "http://" + address
	case err := <-done:
		t.Fatalf("the binary ended before it listened: %v\n%s", err, log)
	case <-time.After(30 * time.Second):
		t.Fatalf("the binary did not start:\n%s", log)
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
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("the binary ended with %v:\n%s", err, log)
		}
	case <-time.After(40 * time.Second):
		t.Errorf("the binary did not stop on SIGTERM:\n%s", log)
	}
}

var listeningLine = regexp.MustCompile(`(?m)^qits-artifacts-goservice listening on (\S+)\n`)

// addressLog keeps a process's output and tells once the address it logs.
type addressLog struct {
	mu      sync.Mutex
	text    []byte
	told    bool
	address chan string
}

func (l *addressLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.text = append(l.text, p...)
	if m := listeningLine.FindSubmatch(l.text); !l.told && m != nil {
		l.told = true
		l.address <- string(m[1])
	}
	return len(p), nil
}

func (l *addressLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return string(l.text)
}
