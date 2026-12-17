package oci

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"sort"
	"strings"
	"syscall"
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

// BrokenManifest is a manifest of the store that cannot be read: its bytes
// are gone or are no manifest. The sweep does not stop on it. It keeps
// every blob of the image that run, because it cannot know which ones the
// manifest names. It removes the manifest's revision link when nothing
// keeps the manifest (it cannot be served), else it keeps it.
type BrokenManifest struct {
	// Name is the image's name in the store: <repository>/<image>.
	Name   string
	Digest string
	// Problem is why it cannot be read.
	Problem string
	// Removed: its revision link and any row of it are gone. Else
	// KeptBecause says what keeps it.
	Removed     bool
	KeptBecause string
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
	// Broken are the manifests the sweep could not read.
	Broken []BrokenManifest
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
	blobs, broken, err := g.sweep(ctx, conn, cutoff, c.KeepBlobs...)
	out.Blobs, out.Broken = blobs, broken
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

// pushedAgain reports whether a removal failed because a file was written
// into the directory while it was removed: a push of the same blob or link.
// The filesystem driver wraps the error in a storagedriver.Error, which
// does not unwrap.
func pushedAgain(err error) bool {
	var driverErr storagedriver.Error
	if errors.As(err, &driverErr) {
		err = driverErr.Detail
	}
	return errors.Is(err, syscall.ENOTEMPTY)
}

// sweep removes every blob that no manifest names and that is older than
// cutoff. The caller holds the store lock exclusively.
//
// It is not distribution's storage.MarkAndSweep: that one has no age rule,
// so it removes the layers of a push that has not sent its manifest yet.
// This one keeps a blob when its file, or a link to it from any image, is
// younger than cutoff. It uses the public storage API only.
//
// A manifest that cannot be read does not stop it (BrokenManifest): every
// blob linked to its image is kept that run, and its revision link is
// removed when no tag, no index of the image, no pin and no young link
// keeps it. The next run then sweeps what only it named.
//
// pinned are digests (sha256:<hex>) that stay whatever names them.
func (g *Registry) sweep(ctx context.Context, conn *pgxpool.Conn, cutoff time.Time, pinned ...string) ([]RemovedBlob, []BrokenManifest, error) {
	if _, err := g.driver.Stat(ctx, storeRoot+"/blobs"); err != nil {
		if isPathNotFound(err) {
			return nil, nil, nil // a store that never held a blob
		}
		return nil, nil, err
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
	var broken []BrokenManifest

	enum, ok := g.ns.(distribution.RepositoryEnumerator)
	if !ok {
		return nil, nil, errors.New("oci: the store cannot list its repositories")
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
		// named: what the readable manifests of this image name. unreadable:
		// its manifests that cannot be read, with why.
		named := map[digest.Digest]struct{}{}
		unreadable := map[digest.Digest]string{}
		var mark func(d digest.Digest, top bool) error
		mark = func(d digest.Digest, top bool) error {
			if _, seen := keep[d]; seen && !top {
				return nil
			}
			keep[d] = struct{}{}
			m, err := ms.Get(ctx, d)
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err() // a cancelled read says nothing about the manifest
				}
				if top {
					unreadable[d] = err.Error()
				}
				return nil // not top: a config or a layer, not a manifest of this image
			}
			for _, ref := range m.References() {
				named[ref.Digest] = struct{}{}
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
		listed := map[digest.Digest]struct{}{}
		err = me.Enumerate(ctx, func(d digest.Digest) error {
			listed[d] = struct{}{}
			return mark(d, true)
		})
		if err != nil && !isPathNotFound(err) {
			return err
		}
		// The enumeration skips a revision link whose bytes are gone. Such a
		// link names no manifest that could be served: find it on its own.
		revisions := storeRoot + "/repositories/" + name + "/_manifests/revisions"
		err = g.driver.Walk(ctx, revisions, func(fi storagedriver.FileInfo) error {
			if fi.IsDir() || path.Base(fi.Path()) != "link" {
				return nil
			}
			at := strings.Split(strings.TrimPrefix(path.Dir(fi.Path()), revisions+"/"), "/")
			if len(at) != 2 {
				return nil
			}
			d := digest.NewDigestFromEncoded(digest.Algorithm(at[0]), at[1])
			if _, ok := listed[d]; !ok && d.Validate() == nil {
				unreadable[d] = "its bytes are gone from the store"
			}
			return nil
		})
		if err != nil && !isPathNotFound(err) {
			return err
		}
		// The layer links of this image. A young link keeps its blob: the
		// manifest that will name it is on its way. With a manifest that
		// cannot be read, every linked blob stays: any of them may be its.
		le, ok := repo.Blobs(ctx).(distribution.ManifestEnumerator)
		if !ok {
			return errors.New("the store cannot list the layers of " + name)
		}
		err = le.Enumerate(ctx, func(d digest.Digest) error {
			info, err := g.driver.Stat(ctx, storeRoot+"/repositories/"+name+"/_layers/"+d.Algorithm().String()+"/"+d.Encoded()+"/link")
			if (err == nil && info.ModTime().After(cutoff)) || len(unreadable) > 0 {
				keep[d] = struct{}{}
			}
			links = append(links, link{name, d})
			return nil
		})
		if err != nil && !isPathNotFound(err) {
			return err
		}
		for _, d := range sortedDigests(unreadable) {
			b, err := g.brokenManifest(ctx, conn, repo, name, d, unreadable[d], named, never, cutoff)
			if err != nil {
				return err
			}
			broken = append(broken, b)
		}
		return nil
	})
	if err != nil && !isPathNotFound(err) {
		return nil, broken, fmt.Errorf("oci: sweep, mark: %w", err)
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
		return nil, broken, fmt.Errorf("oci: sweep, list blobs: %w", err)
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
			// A blob upload does not wait for the store lock. One that
			// commits this blob while it is removed puts its file back, and
			// the directory is not empty any more: the blob is young now.
			if pushedAgain(err) {
				if _, statErr := os.Stat(g.blobFile(d)); statErr == nil {
					delete(dead, d)
					continue
				}
			}
			return removed, broken, fmt.Errorf("oci: sweep, remove %s: %w", d, err)
		}
		removed = append(removed, RemovedBlob{Digest: d.String(), SizeBytes: size})
	}
	// The links to what is gone. A link to a kept blob stays, also an
	// unnamed one: a pusher that found the blob by HEAD relies on it.
	for _, l := range links {
		if _, gone := dead[l.dgst]; gone {
			// A link written again while it is removed (pushedAgain) stays:
			// a manifest PUT checks that its blob exists.
			if err := vacuum.RemoveLayer(l.name, l.dgst); err != nil && !isPathNotFound(err) && !pushedAgain(err) {
				return removed, broken, fmt.Errorf("oci: sweep, unlink %s from %s: %w", l.dgst, l.name, err)
			}
		}
	}
	sort.Slice(removed, func(i, j int) bool { return removed[i].Digest < removed[j].Digest })
	return removed, broken, nil
}

// brokenManifest decides about one manifest of an image that cannot be
// read. It is kept when a tag names it, a readable manifest of the image
// names it (an index), a pin names its digest, or its revision link is
// younger than cutoff. Else its revision link and any row of it go: it
// cannot be served, and nothing that could be served needs it.
func (g *Registry) brokenManifest(ctx context.Context, conn *pgxpool.Conn, repo distribution.Repository, name string, d digest.Digest,
	problem string, named, pinned map[digest.Digest]struct{}, cutoff time.Time) (BrokenManifest, error) {
	b := BrokenManifest{Name: name, Digest: d.String(), Problem: problem}
	tags, err := repo.Tags(ctx).Lookup(ctx, v1.Descriptor{Digest: d})
	if err != nil {
		return b, err
	}
	link := storeRoot + "/repositories/" + name + "/_manifests/revisions/" + d.Algorithm().String() + "/" + d.Encoded() + "/link"
	info, statErr := g.driver.Stat(ctx, link)
	_, isNamed := named[d]
	_, isPinned := pinned[d]
	switch {
	case len(tags) > 0:
		sort.Strings(tags)
		b.KeptBecause = "the tag " + tags[0] + " names it"
	case isNamed:
		b.KeptBecause = "an index of the image names it"
	case isPinned:
		b.KeptBecause = "a pin names its digest"
	case statErr == nil && info.ModTime().After(cutoff):
		b.KeptBecause = "it was pushed within the grace period"
	}
	if b.KeptBecause != "" {
		return b, nil
	}
	if repository, image, ok := split(name); ok {
		key := store.OciDeleteManifestParams{Repository: repository, Image: image, Digest: d.String()}
		if _, err := store.New(conn).OciDeleteManifest(ctx, key); err != nil {
			return b, err
		}
	}
	if err := storage.NewVacuum(ctx, g.driver).RemoveManifest(name, d, nil); err != nil && !isPathNotFound(err) {
		return b, err
	}
	b.Removed = true
	return b, nil
}

func sortedDigests(m map[digest.Digest]string) []digest.Digest {
	out := make([]digest.Digest, 0, len(m))
	for d := range m {
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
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
