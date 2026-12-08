package oci

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/types"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/config"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// start runs the service with the seeded repositories and this family,
// behind the real gate and the real publish guard. java, when set, is the
// Java service to copy from.
func start(t testing.TB, java http.Handler, cfg func(*config.Config)) (*testkit.Env, *Registry) {
	t.Helper()
	env := testkit.Start(t, testkit.Options{Families: []app.Family{repositories.Family(), Family()}, Java: java, Config: cfg})
	g, err := For(env.Deps)
	if err != nil {
		t.Fatal(err)
	}
	return env, g
}

func hostOf(url string) string { return strings.TrimPrefix(url, "http://") }

// as is a crane option: the caller's bearer.
func as(token string) crane.Option { return crane.WithAuth(&authn.Bearer{Token: token}) }

func layer(t testing.TB, size int64) v1.Layer {
	t.Helper()
	l, err := random.Layer(size, "application/vnd.oci.image.layer.v1.tar+gzip")
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func image(t testing.TB, layers ...v1.Layer) v1.Image {
	t.Helper()
	img, err := mutate.AppendLayers(empty.Image, layers...)
	if err != nil {
		t.Fatal(err)
	}
	// An OCI image, as buildkit pushes it.
	return mutate.ConfigMediaType(mutate.MediaType(img, types.OCIManifestSchema1), types.OCIConfigJSON)
}

// indexOf is an OCI index of the images, one platform each.
func indexOf(t testing.TB, images ...v1.Image) v1.ImageIndex {
	t.Helper()
	var adds []mutate.IndexAddendum
	for i, img := range images {
		adds = append(adds, mutate.IndexAddendum{Add: img, Descriptor: v1.Descriptor{
			Platform: &v1.Platform{OS: "linux", Architecture: []string{"amd64", "arm64", "riscv64"}[i%3]},
		}})
	}
	return mutate.IndexMediaType(mutate.AppendManifests(empty.Index, adds...), types.OCIImageIndex)
}

// pushIndex pushes the children by digest and then the index by tag.
func pushIndex(idx v1.ImageIndex, ref, token string) error {
	r, err := name.ParseReference(ref)
	if err != nil {
		return err
	}
	return remote.WriteIndex(r, idx, remote.WithAuth(&authn.Bearer{Token: token}))
}

func digestOf(t testing.TB, l interface{ Digest() (v1.Hash, error) }) v1.Hash {
	t.Helper()
	h, err := l.Digest()
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// blobPath is where the store keeps a blob, below the volume root.
func blobPath(data string, h v1.Hash) string {
	return filepath.Join(data, "oci/docker/registry/v2/blobs", h.Algorithm, h.Hex[:2], h.Hex, "data")
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func mustPush(t testing.TB, img v1.Image, ref string, opts ...crane.Option) {
	t.Helper()
	if err := crane.Push(img, ref, opts...); err != nil {
		t.Fatalf("push %s: %v", ref, err)
	}
}

// mustPullAll pulls ref and reads the config and every layer to the end;
// the client checks each digest.
func mustPullAll(t testing.TB, ref string, opts ...crane.Option) v1.Image {
	t.Helper()
	img, err := crane.Pull(ref, opts...)
	if err != nil {
		t.Fatalf("pull %s: %v", ref, err)
	}
	if err := pullAll(img); err != nil {
		t.Fatalf("pull %s: %v", ref, err)
	}
	return img
}

func pullAll(img v1.Image) error {
	if _, err := img.RawConfigFile(); err != nil {
		return err
	}
	ls, err := img.Layers()
	if err != nil {
		return err
	}
	for _, l := range ls {
		rc, err := l.Compressed()
		if err != nil {
			return err
		}
		_, err = io.Copy(io.Discard, rc)
		rc.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// do sends one request with a bearer and extra headers ("Name: value").
func do(t testing.TB, method, url, bearer string, body io.Reader, headers ...string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, body)
	if err != nil {
		t.Fatal(err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	for _, h := range headers {
		name, value, _ := strings.Cut(h, ": ")
		req.Header.Set(name, value)
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	return res, string(raw)
}

func manifestRow(t testing.TB, env *testkit.Env, image, dgst string) (store.OciManifest, bool) {
	t.Helper()
	row, err := store.New(env.Pool).OciGetManifest(context.Background(), store.OciGetManifestParams{Repository: "qits", Image: image, Digest: dgst})
	return row, err == nil
}

func tagRow(t testing.TB, env *testkit.Env, image, tag string) (store.OciTag, bool) {
	t.Helper()
	row, err := store.New(env.Pool).OciGetTag(context.Background(), store.OciGetTagParams{Repository: "qits", Image: image, Tag: tag})
	return row, err == nil
}

// The driver of the base still writes under /data/oci on the volume.
func TestDriverIsRootedOnTheVolume(t *testing.T) {
	volume, err := blobfs.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	driver, err := Driver(volume)
	if err != nil {
		t.Fatal(err)
	}
	if err := driver.PutContent(context.Background(), "/docker/registry/v2/probe", []byte("x")); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(volume.Root(), "oci", "docker", "registry", "v2", "probe"))
	if err != nil || string(raw) != "x" {
		t.Fatalf("the driver did not write under <volume>/oci: %q %v", raw, err)
	}
}
