package oci

import (
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"

	storagedriver "github.com/distribution/distribution/v3/registry/storage/driver"
	"github.com/distribution/distribution/v3/registry/storage/driver/filesystem"
)

// Root is the OCI engine's directory on the volume: /data/oci. It is the
// one place the service does not lay files out itself: CNCF distribution's
// filesystem driver keeps its digest store there (blobs/sha256/<ab>/<digest>,
// repositories/<name>/_manifests).
const Root = "oci"

// Driver opens distribution's filesystem driver rooted at Root on the
// volume. This is the pinned dependency of the OCI family
// (github.com/distribution/distribution/v3, owner decision 2026-12-08); the
// registry handler, GC and copy-on-read around it are the family's work
// (spike-distribution.md).
func Driver(volume *blobfs.Store) (storagedriver.StorageDriver, error) {
	dir, err := volume.Abs(Root)
	if err != nil {
		return nil, err
	}
	return filesystem.New(filesystem.DriverParameters{RootDirectory: dir, MaxThreads: 100}), nil
}
