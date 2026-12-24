package oci

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/releaseorigin/ownertest"
)

// An image name belongs to the repository that released its newest version (qits-5196).
func TestAnotherRepositoryCannotPublishTheName(t *testing.T) {
	env, _ := start(t, nil)
	ownertest.Run(t, env, ownertest.Kind{Type: "docker", Name: "qits/build-images/ci-base", Free: "qits/other", Noun: "image",
		Publish: func(name string, n int, bearer string) (int, string) {
			err := crane.Push(image(t, layer(t, 256)), hostOf(env.URL)+"/"+name+":2026.1224."+strconv.Itoa(n), as(bearer))
			var answer *transport.Error
			switch {
			case errors.As(err, &answer):
				return answer.StatusCode, err.Error()
			case err != nil:
				return 0, err.Error()
			}
			return 201, ""
		},
		Stored: func(name string, n int) bool {
			_, image, _ := split(name)
			_, ok := tagRow(t, env, image, "2026.1224."+strconv.Itoa(n))
			return ok
		},
	})
}

// A push that is no release works under any name: another tag, or a digest.
func TestAPushThatIsNoReleaseIsNotHeldToTheOwner(t *testing.T) {
	env, _ := start(t, nil)
	ownertest.Released(t, env, "docker", "qits/app", ownertest.OwnerID, "qits-owner", "qits", 1)
	other, ref := ownertest.Token(t, env, ownertest.OtherID), hostOf(env.URL)+"/qits/app"
	img := image(t, layer(t, 256))
	for _, at := range []string{":latest", ":buildcache", ":1", ":2026.1224.5-rc1", "@" + digestOf(t, img).String()} {
		mustPush(t, img, ref+at, as(other))
	}
	// An index of a release: its children go by digest, the version tag is refused.
	err := pushIndex(indexOf(t, img, image(t, layer(t, 256))), ref+":2026.1224.5", other)
	if err == nil || !strings.Contains(err.Error(), "belongs to the repository qits/qits-owner,") {
		t.Errorf("the index of another repository's release: %v", err)
	}
	if _, stored := tagRow(t, env, "app", "2026.1224.5"); stored {
		t.Error("the refused tag is stored")
	}
}

// What the release's push prints, when skopeo is installed: the sentence,
// after "denied: ", which qits-release reads as a failure no other try changes.
func TestSkopeoShowsTheRefusal(t *testing.T) {
	if _, err := exec.LookPath("skopeo"); err != nil {
		t.Skip("skopeo is not installed")
	}
	env, _ := start(t, nil)
	ownertest.Released(t, env, "docker", "qits/app", ownertest.OwnerID, "qits-owner", "qits", 1)
	img := image(t, layer(t, 64<<10))
	dir := t.TempDir()
	if _, err := layout.Write(dir, indexOf(t, img)); err != nil {
		t.Fatal(err)
	}
	push := func(repository, tag string) (string, error) {
		out, err := exec.Command("skopeo", "--insecure-policy", "copy", "--quiet", "--all", "--preserve-digests", "--dest-tls-verify=false",
			"--dest-registry-token", ownertest.Token(t, env, repository), "oci:"+dir, "docker://"+hostOf(env.URL)+"/qits/app:"+tag).CombinedOutput()
		return string(out), err
	}
	out, err := push(ownertest.OtherID, "2026.1224.2")
	t.Logf("skopeo prints: %s", out)
	if err == nil || !strings.Contains(out, "denied: the image name 'qits/app' belongs to the repository qits/qits-owner, which released its newest version") {
		t.Errorf("skopeo: %v %s", err, out)
	}
	if out, err := push(ownertest.OwnerID, "2026.1224.2"); err != nil {
		t.Errorf("the owner's push: %v %s", err, out)
	}
	if left, _ := os.ReadDir(filepath.Join(env.Data, ".tmp")); len(left) != 0 {
		t.Errorf("%d temp files were left", len(left))
	}
}
