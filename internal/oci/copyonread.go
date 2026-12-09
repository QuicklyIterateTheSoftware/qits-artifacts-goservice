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
// blob that is not in the store is fetched from it with this service's own
// bearer, served, and stored through distribution's storage API, so the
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
// serves the local copy. Its layers are not local yet: they follow, one
// miss at a time.
func (g *Registry) copyManifest(r *http.Request, repo distribution.Repository, rt route) error {
	ctx := r.Context()
	got, err := g.fetchManifest(ctx, upstream.CallerOf(r), rt.name, rt.ref)
	if err != nil {
		return err
	}
	return g.storeManifest(ctx, repo, rt.name, rt.ref, got, false)
}

// javaManifest is a manifest as the Java service sent it.
type javaManifest struct {
	raw         []byte
	contentType string
	manifest    distribution.Manifest
	desc        v1.Descriptor
}

// fetchManifest reads one manifest from the Java service, by tag or by
// digest, and checks it: its size, its digest, and that it is a document
// this registry stores. Nothing is stored. A manifest is small (the
// manifest cap), so it is held in memory.
func (g *Registry) fetchManifest(ctx context.Context, who upstream.Caller, name, ref string) (*javaManifest, error) {
	o := blobfs.WriteOptions{MaxBytes: g.limits.OCIManifest}
	if want, err := digest.Parse(ref); err == nil {
		if want.Algorithm() != digest.SHA256 {
			return nil, upstream.ErrNotFound // the Java service knows sha256 only
		}
		o.SHA256 = want.Encoded()
	}
	got, err := g.up.Fetch(ctx, who, Mount+"/"+name+"/manifests/"+ref, o)
	if err != nil {
		return nil, err
	}
	defer got.Temp.Discard()
	f, err := got.Temp.Open()
	if err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(f)
	f.Close()
	if err != nil {
		return nil, err
	}
	contentType := got.Header.Get("Content-Type")
	m, desc, err := distribution.UnmarshalManifest(contentType, raw)
	if err != nil {
		return nil, fmt.Errorf("%w: not a manifest this registry stores: %v", upstream.ErrBroken, err)
	}
	if header := got.Header.Get("Docker-Content-Digest"); header != "" && header != digest.FromBytes(raw).String() {
		return nil, fmt.Errorf("%w: the manifest does not hash to its Docker-Content-Digest", upstream.ErrBroken)
	}
	return &javaManifest{raw: raw, contentType: contentType, manifest: m, desc: desc}, nil
}

// storeManifest puts a manifest of the Java service into the store, under
// the store lock: the manifest, its tag when ref is a tag, and its rows.
// The publisher is not known: the rows say source 'upstream' and
// published_by NULL.
//
// verify says whether the store checks that everything the manifest names
// is here. A copy on a read stores the manifest first, so it cannot check;
// a copy of a whole image (CopyImage) stores it last and checks.
func (g *Registry) storeManifest(ctx context.Context, repo distribution.Repository, name, ref string, got *javaManifest, verify bool) error {
	// The store must outlive a client that hangs up.
	ctx = context.WithoutCancel(ctx)
	conn, release, err := g.lockStore(ctx, true)
	if err != nil {
		return err
	}
	defer release()
	var options []distribution.ManifestServiceOption
	if !verify {
		// Without this option Put refuses a manifest whose layers are not
		// local.
		options = append(options, storage.SkipLayerVerification())
	}
	ms, err := repo.Manifests(ctx, options...)
	if err != nil {
		return err
	}
	dgst, err := ms.Put(ctx, got.manifest)
	if err != nil {
		return err
	}
	repository, image, _ := split(name)
	s := stored{repository: repository, image: image, digest: dgst.String(), contentType: got.contentType, raw: got.raw, source: SourceUpstream}
	if _, err := digest.Parse(ref); err != nil {
		// A tag written here (a push while this copy waited on the Java
		// service) wins: the copy only fills a tag that is absent.
		unlock, err := g.lockTag(ctx, conn, name, ref)
		if err != nil {
			return err
		}
		defer unlock()
		switch _, err := repo.Tags(ctx).Get(ctx, ref); {
		case err == nil:
			g.log.Info("oci: a copied manifest is stored, the tag set here stays", "name", name, "tag", ref)
		case errors.As(err, new(distribution.ErrTagUnknown)):
			desc := got.desc
			desc.Digest = dgst
			if err := repo.Tags(ctx).Tag(ctx, ref, desc); err != nil {
				return err
			}
			s.tag = ref
		default:
			return err
		}
	}
	if err := g.recordOn(ctx, conn, s); err != nil {
		// The copy is in the store and will be served; the repair at the
		// next start writes the rows.
		g.log.Error("oci: a copied manifest is stored, but its rows could not be written", "name", name, "reference", ref, "error", err)
	}
	return nil
}

// fetchBlob reads one blob from the Java service into a temp file on the
// volume, checks its digest and the layer cap there, and puts it into the
// store. It returns the bytes read. On an error nothing is stored.
func (g *Registry) fetchBlob(ctx context.Context, who upstream.Caller, repo distribution.Repository, name string, dgst digest.Digest) (int64, error) {
	if dgst.Algorithm() != digest.SHA256 {
		return 0, upstream.ErrNotFound // the Java service knows sha256 only
	}
	got, err := g.up.Fetch(ctx, who, Mount+"/"+name+"/blobs/"+dgst.String(), blobfs.WriteOptions{MaxBytes: g.limits.OCILayer, SHA256: dgst.Encoded()})
	if err != nil {
		return 0, err
	}
	defer got.Temp.Discard()
	return got.Temp.Size(), g.storeBlob(ctx, repo, dgst, got.Temp)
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
		// Skipped for a while after a failure, like a listing: the answer
		// on a failure is "absent" anyway.
		probe, cancel := context.WithTimeout(upstream.Listing(ctx), probeTimeout)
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
	_, err = g.fetchBlob(ctx, who, repo, rt.name, dgst)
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
