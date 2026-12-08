package npm

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// npmBinary finds the npm CLI: on PATH, or the newest one nvm installed.
func npmBinary() string {
	if path, err := exec.LookPath("npm"); err == nil {
		return path
	}
	home, _ := os.UserHomeDir()
	found, _ := filepath.Glob(filepath.Join(home, ".nvm/versions/node/*/bin/npm"))
	if len(found) == 0 {
		return ""
	}
	slices.Sort(found)
	return found[len(found)-1]
}

// The real npm CLI against the service, behind the real gate and guard:
// publish, install, dist-tag, ping, and a refused re-publish. Skipped when
// npm is not installed.
func TestRealNpmPublishAndInstall(t *testing.T) {
	npm := npmBinary()
	if npm == "" {
		t.Skip("npm is not installed")
	}
	c := newClient(t, start(t, nil, nil))
	registry := c.env.URL + Mount + "/npm/"
	home, cache, pkg, consumer := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	write := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// The token line's key is the registry URL without its scheme. npm sends
	// the token on reads too, which the gate asks for.
	write(filepath.Join(home, ".npmrc"), "//"+strings.TrimPrefix(registry, "http://")+":_authToken="+c.ci+"\n"+
		"registry="+registry+"\n@qits:registry="+registry+"\n")
	write(filepath.Join(pkg, "package.json"), `{"name":"@qits/story-package","version":"1.0.0","description":"a story","main":"index.js","license":"MIT"}`)
	write(filepath.Join(pkg, "index.js"), "module.exports = 'story';\n")
	write(filepath.Join(consumer, "package.json"), `{"name":"consumer","version":"0.0.0","private":true}`)

	run := func(dir string, args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, npm, args...)
		cmd.Dir = dir
		cmd.Env = []string{
			"PATH=" + filepath.Dir(npm) + ":" + os.Getenv("PATH"),
			"HOME=" + home, "npm_config_userconfig=" + filepath.Join(home, ".npmrc"), "npm_config_cache=" + cache,
			"npm_config_update_notifier=false", "npm_config_audit=false", "npm_config_fund=false", "CI=true",
		}
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	must := func(dir string, args ...string) string {
		t.Helper()
		out, err := run(dir, args...)
		if err != nil {
			t.Fatalf("npm %s: %v\n%s", strings.Join(args, " "), err, strings.ReplaceAll(out, c.ci, "<token>"))
		}
		return out
	}

	must(pkg, "ping")
	must(pkg, "publish", "--access", "public")
	// What npm published is on the volume, in npm's layout.
	if _, err := os.Stat(filepath.Join(c.env.Data, "npm/npm/@qits/story-package/-/story-package-1.0.0.tgz")); err != nil {
		t.Fatalf("the tarball is not on the volume: %v", err)
	}
	p := c.packumentOf("@qits/story-package")
	if at(p, "dist-tags", "latest").s != "1.0.0" || at(p, "versions", "1.0.0", "description").s != "a story" {
		t.Errorf("the packument after npm publish: %s", p.compact())
	}

	must(consumer, "install", "@qits/story-package@1.0.0", "--no-audit", "--no-fund")
	var installed struct{ Name, Version string }
	raw, err := os.ReadFile(filepath.Join(consumer, "node_modules/@qits/story-package/package.json"))
	if err != nil || json.Unmarshal(raw, &installed) != nil || installed.Name != "@qits/story-package" || installed.Version != "1.0.0" {
		t.Errorf("the installed package: %s %v", raw, err)
	}
	if raw, err := os.ReadFile(filepath.Join(consumer, "node_modules/@qits/story-package/index.js")); err != nil || string(raw) != "module.exports = 'story';\n" {
		t.Errorf("the installed file: %q %v", raw, err)
	}
	// npm verified the tarball against dist.integrity; the lockfile has it.
	lock, _ := os.ReadFile(filepath.Join(consumer, "package-lock.json"))
	if integrity := at(p, "versions", "1.0.0", "dist", "integrity").s; !strings.Contains(string(lock), integrity) {
		t.Errorf("the lockfile does not carry %s", integrity)
	}

	// npm dist-tag add and ls.
	must(pkg, "dist-tag", "add", "@qits/story-package@1.0.0", "main")
	if out := must(pkg, "dist-tag", "ls", "@qits/story-package"); !strings.Contains(out, "main: 1.0.0") || !strings.Contains(out, "latest: 1.0.0") {
		t.Errorf("npm dist-tag ls: %s", out)
	}
	// A second publish of the version fails. (npm 11 reads the packument and
	// stops by itself; an older npm sends the PUT and prints the 403.)
	out, err := run(pkg, "publish", "--access", "public")
	if err == nil || !(strings.Contains(out, "cannot publish over the previously published versions") || strings.Contains(out, "published versions are immutable")) {
		t.Errorf("a second npm publish: %v\n%s", err, strings.ReplaceAll(out, c.ci, "<token>"))
	}
	// A lower version onto latest is refused; under its own tag it is fine.
	write(filepath.Join(pkg, "package.json"), `{"name":"@qits/story-package","version":"1.0.0-main.gabc","main":"index.js","license":"MIT"}`)
	if out, err := run(pkg, "publish", "--access", "public", "--tag", "latest"); err == nil || !strings.Contains(out, "latest only ever moves forward") {
		t.Errorf("npm publish of a lower latest: %v\n%s", err, strings.ReplaceAll(out, c.ci, "<token>"))
	}
	must(pkg, "publish", "--access", "public", "--tag", "next")
	if got := at(c.packumentOf("@qits/story-package"), "dist-tags").compact(); got != `{"latest":"1.0.0","main":"1.0.0","next":"1.0.0-main.gabc"}` {
		t.Errorf("tags after the npm run: %s", got)
	}
}
