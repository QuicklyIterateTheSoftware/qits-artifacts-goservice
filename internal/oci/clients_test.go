package oci

import (
	"archive/tar"
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

// docker, when it is installed and its daemon answers: log in with a CI
// run's token (the 401, /token and bearer flow of the gate), push an image,
// remove it, pull it back. The daemon treats 127.0.0.1 as a plain-HTTP
// registry. The login goes to a config directory of the test, never to the
// user's.
func TestDocker(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker is not installed")
	}
	if out, err := exec.Command("docker", "info").CombinedOutput(); err != nil {
		t.Skipf("the docker daemon does not answer: %s", out)
	}
	env, g := start(t, nil, nil)
	env.Idp.GrantRoles = []string{testkit.RoleCIRun}
	host := hostOf(env.URL)
	config := t.TempDir()
	docker := func(stdin []byte, args ...string) (string, error) {
		cmd := exec.Command("docker", append([]string{"--config", config}, args...)...)
		cmd.Stdin = bytes.NewReader(stdin)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	must := func(stdin []byte, args ...string) string {
		t.Helper()
		out, err := docker(stdin, args...)
		if err != nil {
			t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return out
	}

	// An image of one small file, made here: nothing comes from the internet.
	var rootfs bytes.Buffer
	tw := tar.NewWriter(&rootfs)
	content := randomBlob(t, 64<<10).raw
	_ = tw.WriteHeader(&tar.Header{Name: "payload", Mode: 0o644, Size: int64(len(content))})
	_, _ = tw.Write(content)
	tw.Close()
	ref := host + "/qits/docker-client-test:1"
	must(rootfs.Bytes(), "import", "-", ref)
	t.Cleanup(func() { _, _ = docker(nil, "rmi", "-f", ref) })

	// Without a login the push is refused.
	if out, err := docker(nil, "push", ref); err == nil {
		t.Fatalf("a push with no login went through:\n%s", out)
	}
	if out, err := docker([]byte("qits_tok_unknown"), "login", host, "-u", "token", "--password-stdin"); err == nil {
		t.Fatalf("a login with an unknown token went through:\n%s", out)
	}
	must([]byte(testkit.LiveToken), "login", host, "-u", "token", "--password-stdin")
	if raw, _ := os.ReadFile(filepath.Join(config, "config.json")); !strings.Contains(string(raw), host) {
		t.Fatalf("the login is not in the test's config: %s", raw)
	}
	must(nil, "push", ref)

	tags, err := g.Tags(t.Context(), "qits", "docker-client-test")
	if err != nil || len(tags) != 1 || tags[0].Tag != "1" || tags[0].PublishedBy == nil {
		t.Fatalf("rows after docker push: %s %v", dump(tags), err)
	}
	must(nil, "rmi", "-f", ref)
	out := must(nil, "pull", ref)
	if !strings.Contains(out, tags[0].Digest) {
		t.Fatalf("docker pulled another digest than %s:\n%s", tags[0].Digest, out)
	}
	// The file comes back whole.
	id := strings.TrimSpace(must(nil, "create", ref, "/payload"))
	t.Cleanup(func() { _, _ = docker(nil, "rm", "-f", id) })
	cmd := exec.Command("docker", "--config", config, "cp", id+":/payload", "-")
	back, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(bytes.NewReader(back))
	if _, err := tr.Next(); err != nil {
		t.Fatal(err)
	}
	var got bytes.Buffer
	_, _ = got.ReadFrom(tr)
	if !bytes.Equal(got.Bytes(), content) {
		t.Fatal("the file changed on its way through the registry")
	}
	must(nil, "logout", host)
}
