package gomod

import (
	"bytes"
	"encoding/pem"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

// The real go command against the service: it downloads a published module
// through GOPROXY, with the credential the platform's clients use (a netrc
// entry, sent as Basic and turned into a bearer by the gate).
//
// The go command sends credentials over HTTPS only, so the service runs
// here with TLS and the command trusts the test certificate.
// QITS_TEST_SCRATCH names a directory for the module cache; without it the
// test's temp directory is used.
func TestGoCommand(t *testing.T) {
	goBin := filepath.Join(runtime.GOROOT(), "bin", "go")
	if _, err := os.Stat(goBin); err != nil {
		if goBin, err = exec.LookPath("go"); err != nil {
			t.Skip("no go command on this machine")
		}
	}
	f := start(t, testkit.Options{})
	srv := httptest.NewUnstartedServer(f.env.Handler)
	srv.StartTLS()
	t.Cleanup(srv.Close)
	host, _ := url.Parse(srv.URL)

	// Publish two versions of a small module, and one with an upper-case path.
	const v1, v2 = "v0.20261207.101500", "v0.20261208.81632"
	m, upper := prefix+"/hello", prefix+"/Team/Greeter"
	for _, v := range []string{v1, v2} {
		for kind, body := range map[string][]byte{
			"mod": goMod(m),
			"zip": zipOf(m, v, "go.mod", string(goMod(m)), "hello.go", "package hello\n\n// Version is the published version.\nconst Version = \""+v+"\"\n", "LICENSE", "test\n"),
		} {
			if res, text := f.put(at(m, v)+"."+kind, body); res.StatusCode != 201 {
				t.Fatalf("publish %s .%s: %d %s", v, kind, res.StatusCode, text)
			}
		}
	}
	upperMod := goMod(upper, m+" "+v1)
	f.put(at(upper, v1)+".mod", upperMod)
	if res, text := f.put(at(upper, v1)+".zip", zipOf(upper, v1, "go.mod", string(upperMod), "greeter.go", "package greeter\n\nimport \""+m+"\"\n\nconst Greeting = \"hello \" + hello.Version\n")); res.StatusCode != 201 {
		t.Fatalf("publish %s: %d %s", upper, res.StatusCode, text)
	}

	scratch := os.Getenv("QITS_TEST_SCRATCH")
	if scratch == "" {
		scratch = t.TempDir()
	}
	work, err := os.MkdirTemp(scratch, "gotool-")
	if err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(work, "modcache")
	write := func(name, content string) string {
		path := filepath.Join(work, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	cert := write("server.pem", string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})))
	// The go command looks a netrc machine up by host and port.
	netrc := write("netrc", "machine "+host.Host+" login "+testkit.GrantClientID+" password "+testkit.GrantClientSecret+"\n")
	write("consumer/go.mod", "module example.com/consumer\n\ngo 1.24\n")
	write("consumer/main.go", "package main\n\nimport (\n\t\"fmt\"\n\n\t\""+upper+"\"\n\t\""+m+"\"\n)\n\nfunc main() { fmt.Println(greeter.Greeting, hello.Version) }\n")
	env := append(os.Environ(),
		"GOPROXY="+srv.URL+Mount+"/go",
		"GONOSUMDB="+prefix, "GONOSUMCHECK=1", "GOPRIVATE=", "GONOPROXY=", "GOINSECURE=", "GOSUMDB=off",
		"GOFLAGS=-mod=mod", "GOWORK=off", "GOTOOLCHAIN=local", "GOVCS=*:off",
		"GOMODCACHE="+cache, "GOAUTH=netrc", "NETRC="+netrc,
		"SSL_CERT_FILE="+cert, "SSL_CERT_DIR="+filepath.Join(work, "no-certs"),
	)
	run := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command(goBin, args...)
		cmd.Dir, cmd.Env = dir, env
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Run(); err != nil {
			t.Fatalf("go %s: %v\n%s", strings.Join(args, " "), err, out.String())
		}
		return out.String()
	}
	t.Cleanup(func() {
		// The module cache is read-only: let the go command remove it.
		cmd := exec.Command(goBin, "clean", "-modcache")
		cmd.Env = env
		_ = cmd.Run()
		_ = os.RemoveAll(work)
	})
	consumer := filepath.Join(work, "consumer")

	// go mod download of one exact version: .info, .mod and .zip.
	out := run(consumer, "mod", "download", "-json", m+"@"+v1)
	if !strings.Contains(out, `"Version": "`+v1+`"`) || strings.Contains(out, `"Error"`) {
		t.Errorf("go mod download: %s", out)
	}
	unpacked, err := os.ReadFile(filepath.Join(cache, prefix, "hello@"+v1, "hello.go"))
	if err != nil || !strings.Contains(string(unpacked), v1) {
		t.Errorf("the unpacked module: %v", err)
	}
	// go list -m -versions reads @v/list.
	if out := run(consumer, "list", "-m", "-versions", m); strings.TrimSpace(out) != m+" "+v1+" "+v2 {
		t.Errorf("go list -m -versions: %q", out)
	}
	// go get of the latest version: @v/list, then the files.
	run(consumer, "get", m+"@latest")
	// go get of a module with upper-case letters: the "!x" paths, and its requirement.
	run(consumer, "get", upper+"@"+v1)
	gomod, _ := os.ReadFile(filepath.Join(consumer, "go.mod"))
	if !strings.Contains(string(gomod), m+" "+v2) || !strings.Contains(string(gomod), upper+" "+v1) {
		t.Errorf("the consumer's go.mod after go get:\n%s", gomod)
	}
	// And the downloaded code builds and runs.
	if out := run(consumer, "run", "."); strings.TrimSpace(out) != "hello "+v2+" "+v2 {
		t.Errorf("go run: %q", out)
	}
}
