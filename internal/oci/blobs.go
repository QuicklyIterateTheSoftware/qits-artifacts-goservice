package oci

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/distribution/distribution/v3"
	"github.com/opencontainers/go-digest"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
)

// readBlob is GET and HEAD /v2/<name>/blobs/<digest>.
func (g *Registry) readBlob(w http.ResponseWriter, r *http.Request, rt route) {
	if r.Method == http.MethodHead {
		if pusher(r) {
			// The run is about to name this blob in a manifest: keep the
			// sweep away from it for the grace period.
			if dgst, err := digest.Parse(rt.dgst); err == nil {
				g.touch(dgst)
			}
		}
		g.app.ServeHTTP(w, r)
		return
	}
	g.app.ServeHTTP(newFileWriter(w, g.stall), r)
}

// storeBlob puts a staged blob into the store through distribution's blob
// writer: it checks the digest again, moves the file into blobs/ and links
// it into the repository. Two stores of the same blob at once are safe: the
// second commit finds the file.
func (g *Registry) storeBlob(ctx context.Context, repo distribution.Repository, dgst digest.Digest, temp *blobfs.Temp) error {
	// The store must outlive a client that hangs up after its last byte.
	ctx = context.WithoutCancel(ctx)
	f, err := temp.Open()
	if err != nil {
		return err
	}
	defer f.Close()
	bw, err := repo.Blobs(ctx).Create(ctx) // an upload session under _uploads
	if err != nil {
		return err
	}
	defer bw.Close()
	if _, err := bw.ReadFrom(f); err != nil {
		_ = bw.Cancel(ctx)
		return err
	}
	if _, err := bw.Commit(ctx, v1.Descriptor{Digest: dgst}); err != nil {
		_ = bw.Cancel(ctx)
		return err
	}
	return nil
}

// touchAfter is how old a blob file must be before a touch moves its time.
const touchAfter = time.Hour

// blobFile is where the store keeps a blob's bytes.
func (g *Registry) blobFile(dgst digest.Digest) string {
	hex := dgst.Encoded()
	return filepath.Join(g.dir, filepath.FromSlash(storeRoot), "blobs", dgst.Algorithm().String(), hex[:2], hex, "data")
}

// touch makes a blob young again, so the sweep's grace period covers a
// push that found the blob and will not upload it. The sweep reads the
// file's time; nothing else does.
func (g *Registry) touch(dgst digest.Digest) {
	if dgst.Validate() != nil {
		return
	}
	file := g.blobFile(dgst)
	st, err := os.Stat(file)
	now := time.Now()
	if err != nil || now.Sub(st.ModTime()) < touchAfter {
		return
	}
	_ = os.Chtimes(file, now, now)
}
