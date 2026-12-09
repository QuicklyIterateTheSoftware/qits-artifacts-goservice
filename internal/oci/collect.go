package oci

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"time"

	"github.com/distribution/distribution/v3"
	"github.com/distribution/distribution/v3/registry/storage"
	storagedriver "github.com/distribution/distribution/v3/registry/storage/driver"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/opencontainers/go-digest"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

// TagRef names one tag: Repository is the first part of the wire name,
// Image the rest.
type TagRef struct{ Repository, Image, Tag string }

// ManifestRef names one manifest of one image. Digest is sha256:<hex>.
type ManifestRef struct{ Repository, Image, Digest string }

// Collection is what a GC run asks the store to remove. Which tags and
// manifests go is the caller's decision (pins, retention); the store only
// refuses what would break an image.
type Collection struct {
	// Tags are removed first.
	Tags []TagRef
	// Manifests are removed after the tags. A manifest that a tag or a
	// surviving index still names, or that was pushed again within Grace,
	// is kept and reported in Collected.Kept.
	Manifests []ManifestRef
	// Grace is how young a blob, a link to it or a manifest must be to be
	// left alone, whatever names it: a push in flight has uploaded layers
	// that no manifest names yet.
	Grace time.Duration
	// TagDigests guards tags against a push between the caller's plan and
	// this call. A tag with an entry here is removed only if it still names
	// that digest (sha256:<hex>) and its row was not written within Grace.
	// Else it is kept and reported in Collected.Kept (KeptTagMoved,
	// KeptTagYoung). The check runs under the store lock, so no push can
	// come between the check and the removal. A tag with no entry is
	// removed whatever it names.
	TagDigests map[TagRef]string
	// KeepBlobs are digests (sha256:<hex>) the blob sweep never removes,
	// named by a manifest or not: bytes a pin names by digest.
	KeepBlobs []string
}

// The reasons of a tag that TagDigests kept.
const (
	// KeptTagMoved: the tag names another digest than the caller saw.
	KeptTagMoved = "the tag names another digest than the plan saw"
	// KeptTagYoung: the tag's row was written within the grace period.
	KeptTagYoung = "the tag was pushed within the grace period"
)

// RemovedBlob is one blob file the sweep removed.
type RemovedBlob struct {
	Digest    string
	SizeBytes int64
}

// Kept is one tag or manifest the caller asked to remove and the store kept.
type Kept struct {
	Tag      *TagRef
	Manifest *ManifestRef
	Reason   string
}

// Collected is what Collect removed.
type Collected struct {
	Tags      []TagRef
	Manifests []ManifestRef
	// Blobs are the files removed: manifests, configs and layers that no
	// manifest of any image names any more. BlobBytes is their sum, the
	// space the volume got back.
	Blobs     []RemovedBlob
	BlobBytes int64
	Kept      []Kept
}

// ErrBusy: another Collect runs, in this process or in the other one.
var ErrBusy = errors.New("oci: a collection is already running")

// Collect removes the tags and the manifests of c, then sweeps: every blob
// that no manifest names and that is older than c.Grace is removed. With an
// empty c it is a plain sweep.
//
// A blob no manifest names goes too, also one that was never named (the
// Java service kept those for ever). Checked for qits-3560: no client of
// the platform pushes a blob without its manifest or reads one by digest
// without reading a manifest first. The one that did, the CI daemon's
// bootstrap upload, is now a daemon binary (/artifacts/daemons). A push
// that stops between its layers and its manifest leaves blobs that go
// after the grace period; a digest pin (Collection.KeepBlobs) keeps one.
//
// It holds the store lock exclusively: manifest PUTs of both processes wait
// (lock.go). Pulls and blob uploads go on. One Collect runs at a time; a
// second one returns ErrBusy.
//
// On an error the store and the rows still agree; what was removed until
// then is in the result.
func (g *Registry) Collect(ctx context.Context, c Collection) (Collected, error) {
	var out Collected
	done, ok, err := app.Lock(ctx, g.db, "oci:collect")
	if err != nil {
		return out, err
	}
	if !ok {
		return out, ErrBusy
	}
	defer done()
	conn, unlock, err := g.lockStore(ctx, false)
	if err != nil {
		return out, err
	}
	defer unlock()
	cutoff := time.Now().Add(-c.Grace)

	for _, t := range c.Tags {
		if want, guarded := c.TagDigests[t]; guarded {
			reason, err := g.tagChanged(ctx, conn, t, want, cutoff)
			if err != nil {
				return out, fmt.Errorf("oci: collect %s/%s:%s: %w", t.Repository, t.Image, t.Tag, err)
			}
			if reason != "" {
				out.Kept = append(out.Kept, Kept{Tag: &t, Reason: reason})
				continue
			}
		}
		if err := g.collectTag(ctx, conn, t, &out); err != nil {
			return out, fmt.Errorf("oci: collect %s/%s:%s: %w", t.Repository, t.Image, t.Tag, err)
		}
	}
	// An index goes before its children: a child is kept while an index
	// names it. A second pass takes the children whose index went in the first.
	pending := c.Manifests
	for pass := 0; pass < 2 && len(pending) > 0; pass++ {
		var again []ManifestRef
		for _, m := range pending {
			retry, err := g.collectManifest(ctx, conn, m, cutoff, pass == 1, &out)
			if err != nil {
				return out, fmt.Errorf("oci: collect %s/%s@%s: %w", m.Repository, m.Image, m.Digest, err)
			}
			if retry {
				again = append(again, m)
			}
		}
		pending = again
	}
	blobs, err := g.sweep(ctx, cutoff, c.KeepBlobs...)
	out.Blobs = blobs
	for _, b := range blobs {
		out.BlobBytes += b.SizeBytes
	}
	return out, err
}

// tagChanged answers why a tag must stay although the caller condemned it:
// it names another digest than want, or its row is younger than cutoff. It
// answers "" when the tag may go, and also when the tag or the image is not
// in the store (collectTag reports that). The caller holds the store lock,
// so the answer stays true until the tag is removed.
func (g *Registry) tagChanged(ctx context.Context, conn *pgxpool.Conn, t TagRef, want string, cutoff time.Time) (string, error) {
	repo, err := g.repository(ctx, t.Repository+"/"+t.Image)
	if err != nil {
		return "", nil
	}
	// The store is asked first: it is what a pull is served from.
	desc, err := repo.Tags(ctx).Get(ctx, t.Tag)
	var unknown distribution.ErrTagUnknown
	if errors.As(err, &unknown) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if desc.Digest.String() != want {
		return KeptTagMoved, nil
	}
	row, err := store.New(conn).OciGetTag(ctx, store.OciGetTagParams{Repository: t.Repository, Image: t.Image, Tag: t.Tag})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil // no row: nothing says when it was pushed
	}
	if err != nil {
		return "", err
	}
	if row.Digest != want {
		return KeptTagMoved, nil
	}
	if row.UpdatedAt.Valid && row.UpdatedAt.Time.After(cutoff) {
		return KeptTagYoung, nil
	}
	return "", nil
}

func (g *Registry) collectTag(ctx context.Context, conn *pgxpool.Conn, t TagRef, out *Collected) error {
	repo, err := g.repository(ctx, t.Repository+"/"+t.Image)
	if err != nil {
		out.Kept = append(out.Kept, Kept{Tag: &t, Reason: "not an image name"})
		return nil
	}
	_, err = repo.Tags(ctx).Get(ctx, t.Tag)
	var unknown distribution.ErrTagUnknown
	missing := errors.As(err, &unknown)
	if err != nil && !missing {
		return err
	}
	// The row goes first, in a transaction that ends after the file is
	// gone: a row must not claim a tag the store lacks.
	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	if _, err := store.New(tx).OciDeleteTag(ctx, store.OciDeleteTagParams{Repository: t.Repository, Image: t.Image, Tag: t.Tag}); err != nil {
		return err
	}
	if !missing {
		if err := repo.Tags(ctx).Untag(ctx, t.Tag); err != nil {
			return err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if missing {
		out.Kept = append(out.Kept, Kept{Tag: &t, Reason: "no such tag in the store"})
		return nil
	}
	out.Tags = append(out.Tags, t)
	return nil
}

// collectManifest removes one manifest, unless that would break an image.
// retry is true when an index still names it and final is not set: the
// index may be removed later in the same run.
func (g *Registry) collectManifest(ctx context.Context, conn *pgxpool.Conn, m ManifestRef, cutoff time.Time, final bool, out *Collected) (retry bool, err error) {
	keep := func(reason string) { out.Kept = append(out.Kept, Kept{Manifest: &m, Reason: reason}) }
	name := m.Repository + "/" + m.Image
	dgst, err := digest.Parse(m.Digest)
	if err != nil {
		keep("not a digest")
		return false, nil
	}
	repo, err := g.repository(ctx, name)
	if err != nil {
		keep("not an image name")
		return false, nil
	}
	ms, err := repo.Manifests(ctx)
	if err != nil {
		return false, err
	}
	exists, err := ms.Exists(ctx, dgst)
	if err != nil {
		return false, err
	}
	q := store.New(conn)
	key := store.OciDeleteManifestParams{Repository: m.Repository, Image: m.Image, Digest: m.Digest}
	if !exists {
		// Not in the store: a row for it claims too much. Remove it.
		if _, err := q.OciDeleteManifest(ctx, key); err != nil {
			return false, err
		}
		keep("no such manifest in the store")
		return false, nil
	}
	// The store is asked, not the rows: with every writer paused it is exact.
	tags, err := repo.Tags(ctx).Lookup(ctx, v1.Descriptor{Digest: dgst})
	if err != nil {
		return false, err
	}
	if len(tags) > 0 {
		sort.Strings(tags)
		keep("the tag " + tags[0] + " still names it")
		return false, nil
	}
	parents, err := q.OciParentsOf(ctx, store.OciParentsOfParams{Repository: m.Repository, Image: m.Image, RefDigest: m.Digest})
	if err != nil {
		return false, err
	}
	if len(parents) > 0 {
		if !final {
			return true, nil
		}
		keep("the index " + parents[0] + " still names it")
		return false, nil
	}
	link := storeRoot + "/repositories/" + name + "/_manifests/revisions/" + dgst.Algorithm().String() + "/" + dgst.Encoded() + "/link"
	if info, err := g.driver.Stat(ctx, link); err == nil && info.ModTime().After(cutoff) {
		keep("pushed within the grace period")
		return false, nil
	}
	tx, err := conn.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	if _, err := store.New(tx).OciDeleteManifest(ctx, key); err != nil {
		return false, err
	}
	// Removes the link only. The manifest's bytes go with the sweep.
	if err := ms.Delete(ctx, dgst); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	out.Manifests = append(out.Manifests, m)
	return false, nil
}

func isPathNotFound(err error) bool {
	var notFound storagedriver.PathNotFoundError
	return errors.As(err, &notFound)
}

// sweep removes every blob that no manifest names and that is older than
// cutoff. The caller holds the store lock exclusively.
//
// It is not distribution's storage.MarkAndSweep: that one has no age rule,
// so it removes the layers of a push that has not sent its manifest yet.
// This one keeps a blob when its file, or a link to it from any image, is
// younger than cutoff. It uses the public storage API only.
//
// It fails closed: a manifest that cannot be read ends the sweep before
// anything is removed, because its layers could not be marked.
//
// pinned are digests (sha256:<hex>) that stay whatever names them.
func (g *Registry) sweep(ctx context.Context, cutoff time.Time, pinned ...string) ([]RemovedBlob, error) {
	if _, err := g.driver.Stat(ctx, storeRoot+"/blobs"); err != nil {
		if isPathNotFound(err) {
			return nil, nil // a store that never held a blob
		}
		return nil, err
	}
	keep := map[digest.Digest]struct{}{}
	// Its own set, so it does not change how the manifests are marked.
	never := map[digest.Digest]struct{}{}
	for _, p := range pinned {
		// A text that is no digest names no blob file.
		if d, err := digest.Parse(p); err == nil {
			never[d] = struct{}{}
		}
	}
	type link struct {
		name string
		dgst digest.Digest
	}
	var links []link

	enum, ok := g.ns.(distribution.RepositoryEnumerator)
	if !ok {
		return nil, errors.New("oci: the store cannot list its repositories")
	}
	err := enum.Enumerate(ctx, func(name string) error {
		repo, err := g.repository(ctx, name)
		if err != nil {
			return err
		}
		ms, err := repo.Manifests(ctx)
		if err != nil {
			return err
		}
		var mark func(d digest.Digest, top bool) error
		mark = func(d digest.Digest, top bool) error {
			if _, seen := keep[d]; seen && !top {
				return nil
			}
			keep[d] = struct{}{}
			m, err := ms.Get(ctx, d)
			if err != nil {
				if !top {
					return nil // a config or a layer: not a manifest of this image
				}
				return fmt.Errorf("the manifest %s of %s cannot be read: %w", d, name, err)
			}
			for _, ref := range m.References() {
				if err := mark(ref.Digest, false); err != nil {
					return err
				}
			}
			return nil
		}
		me, ok := ms.(distribution.ManifestEnumerator)
		if !ok {
			return errors.New("the store cannot list the manifests of " + name)
		}
		if err := me.Enumerate(ctx, func(d digest.Digest) error { return mark(d, true) }); err != nil && !isPathNotFound(err) {
			return err
		}
		// The layer links of this image. A young link keeps its blob: the
		// manifest that will name it is on its way.
		le, ok := repo.Blobs(ctx).(distribution.ManifestEnumerator)
		if !ok {
			return errors.New("the store cannot list the layers of " + name)
		}
		err = le.Enumerate(ctx, func(d digest.Digest) error {
			info, err := g.driver.Stat(ctx, storeRoot+"/repositories/"+name+"/_layers/"+d.Algorithm().String()+"/"+d.Encoded()+"/link")
			if err == nil && info.ModTime().After(cutoff) {
				keep[d] = struct{}{}
			}
			links = append(links, link{name, d})
			return nil
		})
		if err != nil && !isPathNotFound(err) {
			return err
		}
		return nil
	})
	if err != nil && !isPathNotFound(err) {
		return nil, fmt.Errorf("oci: sweep, mark: %w", err)
	}

	// The dead: not named, and the file is old. The file's own age counts
	// too, because the list above only knows images that have a manifest:
	// the first push to a new image has no link it could have seen.
	dead := map[digest.Digest]int64{}
	err = g.ns.Blobs().Enumerate(ctx, func(d digest.Digest) error {
		if _, ok := keep[d]; ok {
			return nil
		}
		if _, ok := never[d]; ok {
			return nil
		}
		if st, err := os.Stat(g.blobFile(d)); err == nil && !st.ModTime().After(cutoff) {
			dead[d] = st.Size()
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("oci: sweep, list blobs: %w", err)
	}

	vacuum := storage.NewVacuum(ctx, g.driver)
	var removed []RemovedBlob
	for d, size := range dead {
		// Look once more, just before the removal: a HEAD or a mount of a
		// pusher may have made the blob young (touch) since the list.
		if st, err := os.Stat(g.blobFile(d)); err != nil || st.ModTime().After(cutoff) {
			delete(dead, d)
			continue
		}
		if err := vacuum.RemoveBlob(d.String()); err != nil {
			return removed, fmt.Errorf("oci: sweep, remove %s: %w", d, err)
		}
		removed = append(removed, RemovedBlob{Digest: d.String(), SizeBytes: size})
	}
	// The links to what is gone. A link to a kept blob stays, also an
	// unnamed one: a pusher that found the blob by HEAD relies on it.
	for _, l := range links {
		if _, gone := dead[l.dgst]; gone {
			if err := vacuum.RemoveLayer(l.name, l.dgst); err != nil && !isPathNotFound(err) {
				return removed, fmt.Errorf("oci: sweep, unlink %s from %s: %w", l.dgst, l.name, err)
			}
		}
	}
	sort.Slice(removed, func(i, j int) bool { return removed[i].Digest < removed[j].Digest })
	return removed, nil
}

// PurgeUploads removes upload sessions that were started more than maxAge
// ago: a push that never finished. It returns how many went. Only one
// process does it at a time; the other one skips.
func (g *Registry) PurgeUploads(ctx context.Context, maxAge time.Duration) (int, error) {
	done, ok, err := app.Lock(ctx, g.db, "oci:purge-uploads")
	if err != nil || !ok {
		return 0, err
	}
	defer done()
	if _, err := g.driver.Stat(ctx, storeRoot+"/repositories"); err != nil {
		if isPathNotFound(err) {
			return 0, nil
		}
		return 0, err
	}
	deleted, errs := storage.PurgeUploads(ctx, g.driver, time.Now().Add(-maxAge), true)
	for _, err := range errs {
		if !isPathNotFound(err) {
			return len(deleted), err
		}
	}
	return len(deleted), nil
}
