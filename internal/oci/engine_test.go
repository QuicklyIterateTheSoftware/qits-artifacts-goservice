package oci

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
)

// The base builds and links with distribution, and its driver writes under
// /data/oci on the volume.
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
