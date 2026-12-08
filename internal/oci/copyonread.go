package oci

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/distribution/distribution/v3"
	"github.com/distribution/distribution/v3/registry/storage"
	"github.com/opencontainers/go-digest"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
)

// Copy on read: while the Java service is the upstream, a manifest or a
// blob that is not in the store is fetched from it with the caller's own
// credential, served, and stored through distribution's storage API, so the
// next read is local. Every call to the upstream of this family is in this
// file and in listTags (http.go).
//
// "Is it local?" is asked of the storage API before the handler runs. The
// handler has no hook between "decided 404" and "wrote 404".
//
// The rules when the Java service is slow or down:
//
//	GET of a manifest or a blob     502: the caller must not take it for absent
//	HEAD of a manifest, a CI run    404: the check before a push; the run pushes
//	HEAD of a manifest, others      502: a presence check fails closed (qits-ci)
//	HEAD of a blob                  404: a blob-exists check; the pusher uploads
//	POST (mount), PATCH, PUT        never ask the Java service
//	tags/list                       502: half a list would read as the whole

// probeTimeout bounds the question "does the Java service have this blob"
// on a HEAD, which a push asks for every layer.
var probeTimeout = 5 * time.Second

func manifestIsLocal(ctx context.Context, repo distribution.Repository, ref string) bool {
	if dgst, err := digest.Parse(ref); err == nil {
		ms, err := repo.Manifests(ctx)
		if err != nil {
			return false
		}
		ok, _ := ms.Exists(ctx, dgst)
		return ok
	}
	_, err := repo.Tags(ctx).Get(ctx, ref)
	return err == nil
}

// copyManifest fetches a manifest from the Java service and stores it, with
// its tag when it was asked for by tag, and with its rows. The handler then
// serves the local copy. The publisher is not known: the rows say
// source 'upstream' and published_by NULL.
func (g *Registry) copyManifest(r *http.Request, repo distribution.Repository, rt route) error {
	ctx := r.Context()
	o := blobfs.WriteOptions{MaxBytes: g.limits.OCIManifest}
	want, err := digest.Parse(rt.ref)
	byDigest := err == nil
	if byDigest && want.Algorithm() != digest.SHA256 {
		return upstream.ErrNotFound // the Java service knows sha256 only
	}
	if byDigest {
		o.SHA256 = want.Encoded()
	}
	got, err := g.up.Fetch(ctx, upstream.CallerOf(r), r.URL.EscapedPath(), o)
	if err != nil {
		return err
	}
	defer got.Temp.Discard()
	f, err := got.Temp.Open()
	if err != nil {
		return err
	}
	raw, err := io.ReadAll(f)
	f.Close()
	if err != nil {
		return err
	}
	contentType := got.Header.Get("Content-Type")
	m, desc, err := distribution.UnmarshalManifest(contentType, raw)
	if err != nil {
		return fmt.Errorf("%w: not a manifest this registry stores: %v", upstream.ErrBroken, err)
	}
	if header := got.Header.Get("Docker-Content-Digest"); header != "" && header != digest.FromBytes(raw).String() {
		return fmt.Errorf("%w: the manifest does not hash to its Docker-Content-Digest", upstream.ErrBroken)
	}

	// The store must outlive a client that hangs up.
	ctx = context.WithoutCancel(ctx)
	conn, release, err := g.lockStore(ctx, true)
	if err != nil {
		return err
	}
	defer release()
	// Without this option Put refuses the manifest: its layers are not
	// local yet. They follow, one miss at a time.
	ms, err := repo.Manifests(ctx, storage.SkipLayerVerification())
	if err != nil {
		return err
	}
	dgst, err := ms.Put(ctx, m)
	if err != nil {
		return err
	}
	repository, image, _ := split(rt.name)
	s := stored{repository: repository, image: image, digest: dgst.String(), contentType: contentType, raw: raw, source: SourceUpstream}
	if !byDigest {
		desc.Digest = dgst
		if err := repo.Tags(ctx).Tag(ctx, rt.ref, desc); err != nil {
			return err
		}
		s.tag = rt.ref
	}
	if err := g.recordOn(ctx, conn, s); err != nil {
		// The copy is in the store and will be served; the repair at the
		// next start writes the rows.
		g.log.Error("oci: a copied manifest is stored, but its rows could not be written", "name", rt.name, "reference", rt.ref, "error", err)
	}
	return nil
}

// readBlob is GET and HEAD /v2/<name>/blobs/<digest>.
func (g *Registry) readBlob(w http.ResponseWriter, r *http.Request, rt route) {
	ctx := r.Context()
	dgst, err := digest.Parse(rt.dgst)
	repo, rerr := g.repository(ctx, rt.name)
	if err != nil || rerr != nil {
		g.app.ServeHTTP(w, r) // distribution answers DIGEST_INVALID
		return
	}
	local := func() {
		if r.Method == http.MethodHead {
			if pusher(r) {
				// The run is about to name this blob in a manifest: keep
				// the sweep away from it for the grace period.
				g.touch(dgst)
			}
			g.app.ServeHTTP(w, r)
			return
		}
		g.app.ServeHTTP(newFileWriter(w, g.stall), r)
	}
	if _, err := repo.Blobs(ctx).Stat(ctx, dgst); err == nil || !g.up.Enabled() || dgst.Algorithm() != digest.SHA256 {
		local() // also the 404 when the upstream is off
		return
	}
	who, path := upstream.CallerOf(r), r.URL.EscapedPath()
	o := blobfs.WriteOptions{MaxBytes: g.limits.OCILayer, SHA256: dgst.Encoded()}

	if r.Method == http.MethodGet && r.Header.Get("Range") == "" {
		// Stream to the client and to a temp file at once, then store.
		err := g.up.Relay(w, r, path, o, nil, func(got *upstream.Fetched) error {
			return g.storeBlob(ctx, repo, dgst, got.Temp)
		})
		switch {
		case err == nil, errors.Is(err, upstream.ErrServed):
		case errors.Is(err, upstream.ErrNotFound), errors.Is(err, upstream.ErrOff):
			local()
		default:
			g.upstreamError(w, r, err)
		}
		return
	}

	// HEAD, or a GET with a Range: these cannot be served while they are
	// copied. Store the whole blob first, then serve the local copy. A HEAD
	// that says "present" must make it present: the pusher then skips the
	// upload and names the blob in its manifest.
	head := r.Method == http.MethodHead
	if head {
		probe, cancel := context.WithTimeout(ctx, probeTimeout)
		there, _, err := g.up.Exists(probe, who, path)
		cancel()
		if err != nil {
			g.log.Warn("oci: the Java service could not be asked for a blob; answering the HEAD as absent", "name", rt.name, "digest", rt.dgst, "error", err)
		}
		if err != nil || !there {
			local()
			return
		}
	}
	got, err := g.up.Fetch(ctx, who, path, o)
	if err == nil {
		err = g.storeBlob(ctx, repo, dgst, got.Temp)
		got.Temp.Discard()
	}
	switch {
	case err == nil, errors.Is(err, upstream.ErrNotFound), errors.Is(err, upstream.ErrOff):
		local()
	case head:
		g.log.Warn("oci: a blob could not be copied from the Java service; answering the HEAD as absent", "name", rt.name, "digest", rt.dgst, "error", err)
		local()
	default:
		g.upstreamError(w, r, err)
	}
}

// storeBlob puts a staged blob into the store through distribution's blob
// writer: it checks the digest again, moves the file into blobs/ and links
// it into the repository. Two copies of the same blob at once are safe: the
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
