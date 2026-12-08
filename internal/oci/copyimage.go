package oci

import (
	"context"
	"errors"
	"fmt"

	"github.com/distribution/distribution/v3"
	"github.com/distribution/reference"
	"github.com/opencontainers/go-digest"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
)

// The copy of a whole image, for the backfill: the same fetch and the same
// store as a copy on a read (fetchManifest, storeManifest, fetchBlob and
// storeBlob in copyonread.go), driven by the manifest and not by a client.

// maxIndexDepth is how deep an index may name another index.
const maxIndexDepth = 4

// CopyImage copies one image from the Java service into the store of d's
// volume. See Registry.CopyImage.
func CopyImage(ctx context.Context, d *app.Deps, who upstream.Caller, name, reference string) (copied bool, bytes int64, err error) {
	g, err := For(d)
	if err != nil {
		return false, 0, err
	}
	return g.CopyImage(ctx, who, name, reference)
}

// CopyImage copies one image from the Java service into the store, with no
// client read. name is <repository>/<image>; reference is a tag or a
// digest. who is the credential the Java service is asked with.
//
// It copies the manifest, its config and every layer; for an index, every
// child manifest with its config and layers. Blobs go first and the
// manifest last, and the store checks the manifest against what is here,
// so a manifest is never stored before what it names. The rows are those
// of a copy on a read: source 'upstream', no publisher.
//
// A second call does nothing: when everything is here the answer is
// (false, 0, nil) and the Java service is not asked. A call that failed
// half-way keeps the blobs it stored; the next call fetches the rest. A
// manifest that is here already (a copy on a read stores the manifest
// before its layers) is not fetched again: what it names is completed.
//
// copied says whether this call stored anything. bytes counts what this
// call read from the Java service: manifests and blobs.
//
// Errors: upstream.ErrOff when no Java service is configured; an error that
// wraps upstream.ErrNotFound when the Java service does not have the
// image, or a part of it; repositories.ErrNotFound or ErrWrongType
// (wrapped) when the first part of name is not an OCI repository.
//
// Memory is bounded: a manifest is held in memory (the manifest cap), a
// blob is staged on the volume.
func (g *Registry) CopyImage(ctx context.Context, who upstream.Caller, name, reference string) (copied bool, bytes int64, err error) {
	if !g.up.Enabled() {
		return false, 0, upstream.ErrOff
	}
	repository, _, ok := split(name)
	if !ok {
		return false, 0, fmt.Errorf("oci: copy image: %q is not <repository>/<image>", name)
	}
	if reference == "" {
		return false, 0, fmt.Errorf("oci: copy image %s: no tag or digest", name)
	}
	if _, err := repositories.Find(ctx, g.db, repository, repositories.OCIImages); err != nil {
		return false, 0, fmt.Errorf("oci: copy image %s: repository %s: %w", name, repository, err)
	}
	repo, err := g.repository(ctx, name)
	if err != nil {
		return false, 0, fmt.Errorf("oci: copy image: %w", err)
	}
	c := &imageCopy{g: g, who: who, repo: repo, name: name}
	if err := c.manifest(ctx, reference, 0); err != nil {
		return c.copied, c.bytes, fmt.Errorf("oci: copy image %s:%s: %w", name, reference, err)
	}
	return c.copied, c.bytes, nil
}

// imageCopy is one run of CopyImage.
type imageCopy struct {
	g      *Registry
	who    upstream.Caller
	repo   distribution.Repository
	name   string
	copied bool
	bytes  int64
}

// manifest makes one manifest complete in the store: first everything it
// names, then the manifest itself when it is not here yet.
func (c *imageCopy) manifest(ctx context.Context, ref string, depth int) error {
	raw, mediaType, local, err := c.g.localManifest(ctx, c.repo, ref)
	if err != nil {
		return err
	}
	var got *javaManifest
	if !local {
		if got, err = c.g.fetchManifest(ctx, c.who, c.name, ref); err != nil {
			return fmt.Errorf("manifest %s: %w", ref, err)
		}
		c.bytes += int64(len(got.raw))
		raw, mediaType = got.raw, got.contentType
	}
	d, err := describe(raw, mediaType)
	if err != nil {
		return fmt.Errorf("manifest %s: %w: %v", ref, upstream.ErrBroken, err)
	}
	for _, r := range d.refs {
		switch r.Kind {
		case KindManifest:
			if depth >= maxIndexDepth {
				return fmt.Errorf("manifest %s: %w: its indexes are nested too deep", ref, upstream.ErrBroken)
			}
			if err := c.manifest(ctx, r.Digest, depth+1); err != nil {
				return err
			}
		case KindConfig, KindLayer:
			if err := c.blob(ctx, digest.Digest(r.Digest)); err != nil {
				return fmt.Errorf("blob %s: %w", r.Digest, err)
			}
		}
		// A foreign layer is never held by a registry.
	}
	if local {
		return nil
	}
	if err := c.g.storeManifest(ctx, c.repo, c.name, ref, got, true); err != nil {
		return fmt.Errorf("manifest %s: %w", ref, err)
	}
	c.copied = true
	return nil
}

// blob makes one blob present in the image's repository: it is there, or
// it is in the store under another image and gets a link, or it is fetched.
func (c *imageCopy) blob(ctx context.Context, dgst digest.Digest) error {
	g := c.g
	if _, err := c.repo.Blobs(ctx).Stat(ctx, dgst); err == nil {
		// Keep the sweep away from it until the manifest is stored.
		g.touch(dgst)
		return nil
	}
	if linked, err := g.linkBlob(ctx, c.repo, dgst); err != nil {
		return err
	} else if linked {
		c.copied = true
		return nil
	}
	n, err := g.fetchBlob(ctx, c.who, c.repo, c.name, dgst)
	if err != nil {
		return err
	}
	c.bytes += n
	c.copied = true
	return nil
}

// localManifest reads a manifest from the store by tag or by digest. local
// is false when the store does not have it.
func (g *Registry) localManifest(ctx context.Context, repo distribution.Repository, ref string) (raw []byte, mediaType string, local bool, err error) {
	dgst, perr := digest.Parse(ref)
	if perr != nil {
		desc, err := repo.Tags(ctx).Get(ctx, ref)
		if err != nil {
			var unknownTag distribution.ErrTagUnknown
			var unknownRepo distribution.ErrRepositoryUnknown
			if errors.As(err, &unknownTag) || errors.As(err, &unknownRepo) {
				return nil, "", false, nil
			}
			return nil, "", false, err
		}
		dgst = desc.Digest
	}
	ms, err := repo.Manifests(ctx)
	if err != nil {
		return nil, "", false, err
	}
	m, err := ms.Get(ctx, dgst)
	if err != nil {
		var unknownRevision distribution.ErrManifestUnknownRevision
		var unknown distribution.ErrManifestUnknown
		var unknownRepo distribution.ErrRepositoryUnknown
		if errors.As(err, &unknownRevision) || errors.As(err, &unknown) || errors.As(err, &unknownRepo) {
			return nil, "", false, nil
		}
		return nil, "", false, err
	}
	mediaType, raw, err = m.Payload()
	if err != nil {
		return nil, "", false, err
	}
	return raw, mediaType, true, nil
}

// linkBlob links a blob that the store holds under another image into
// repo, with no copy: the store keeps every blob once. linked is false when
// the store does not hold the blob.
func (g *Registry) linkBlob(ctx context.Context, repo distribution.Repository, dgst digest.Digest) (linked bool, err error) {
	stat, err := g.ns.BlobStatter().Stat(ctx, dgst)
	if err != nil {
		return false, nil // not in the store: the caller fetches it
	}
	from, err := reference.WithDigest(repo.Named(), dgst)
	if err != nil {
		return false, err
	}
	// The blob may be old and named by nothing: keep the sweep away from it.
	g.touch(dgst)
	ctx = context.WithoutCancel(ctx)
	bw, err := repo.Blobs(ctx).Create(ctx, mountKnown{from: from, stat: stat})
	var mounted distribution.ErrBlobMounted
	if errors.As(err, &mounted) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	// The link was not written, and the store opened an upload session.
	_ = bw.Cancel(ctx)
	_ = bw.Close()
	return false, nil
}

// mountKnown is a blob create option: link a blob whose descriptor is
// known already, so the store does not look for it in a source repository.
type mountKnown struct {
	from reference.Canonical
	stat v1.Descriptor
}

func (m mountKnown) Apply(v any) error {
	opts, ok := v.(*distribution.CreateOptions)
	if !ok {
		return errors.New("oci: unexpected options type of a blob create")
	}
	opts.Mount.ShouldMount = true
	opts.Mount.From = m.from
	opts.Mount.Stat = &m.stat
	return nil
}
