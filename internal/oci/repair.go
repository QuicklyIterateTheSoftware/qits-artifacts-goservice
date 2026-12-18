package oci

import (
	"context"
	"errors"

	"github.com/distribution/distribution/v3"
	"github.com/opencontainers/go-digest"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

// Repaired counts what a repair changed in the rows.
type Repaired struct {
	ManifestsAdded, ManifestsRemoved int
	TagsSet, TagsRemoved             int
}

// Changed reports whether the repair changed a row.
func (r Repaired) Changed() bool { return r != Repaired{} }

type manifestKey struct{ repository, image, digest string }
type tagKey struct{ repository, image, tag string }

// difference is what the rows say that the store does not, and the reverse.
type difference struct {
	addManifests []manifestKey
	delManifests []manifestKey
	setTags      map[tagKey]string
	delTags      []tagKey
}

func (d difference) empty() bool {
	return len(d.addManifests)+len(d.delManifests)+len(d.setTags)+len(d.delTags) == 0
}

// Repair makes the rows match the store. The store is the truth: a
// manifest or a tag there without a row gets one (source 'repair', no
// publisher), a tag row with another digest is corrected, and a row for
// something the store lacks is removed.
//
// The rows fall behind the store only when a process dies between a file
// and its row. Start runs Repair once; only one process does it.
//
// It first compares without a lock. Only when something differs does it
// take the store lock exclusively, compare again and write: a manifest PUT
// that was between its file and its row during the first look is then done.
func (g *Registry) Repair(ctx context.Context) (Repaired, error) {
	var out Repaired
	done, ok, err := app.Lock(ctx, g.db, "oci:repair")
	if err != nil || !ok {
		return out, err
	}
	defer done()
	diff, err := g.compare(ctx, g.queries())
	if err != nil || diff.empty() {
		return out, err
	}
	conn, unlock, err := g.lockStore(ctx, false)
	if err != nil {
		return out, err
	}
	defer unlock()
	if diff, err = g.compare(ctx, store.New(conn)); err != nil {
		return out, err
	}
	tx, err := conn.Begin(ctx)
	if err != nil {
		return out, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	q := store.New(tx)
	for _, k := range diff.addManifests {
		raw, mediaType, err := g.document(ctx, k)
		if err != nil {
			g.log.Warn("oci: repair: a manifest in the store cannot be read; it gets no row", "repository", k.repository, "image", k.image, "digest", k.digest, "error", err)
			continue
		}
		d, err := describe(raw, mediaType)
		if err != nil {
			continue
		}
		s := stored{repository: k.repository, image: k.image, digest: k.digest, raw: raw, source: SourceRepair}
		if err := g.recordIn(ctx, tx, s, d); err != nil {
			return out, err
		}
		out.ManifestsAdded++
	}
	for _, k := range diff.delManifests {
		if _, err := q.OciDeleteManifest(ctx, store.OciDeleteManifestParams{Repository: k.repository, Image: k.image, Digest: k.digest}); err != nil {
			return out, err
		}
		out.ManifestsRemoved++
	}
	now := stamp(g.now())
	for k, dgst := range diff.setTags {
		if err := q.OciUpsertTag(ctx, store.OciUpsertTagParams{Repository: k.repository, Image: k.image, Tag: k.tag, Digest: dgst, Source: SourceRepair, Now: now}); err != nil {
			return out, err
		}
		out.TagsSet++
	}
	for _, k := range diff.delTags {
		if _, err := q.OciDeleteTag(ctx, store.OciDeleteTagParams{Repository: k.repository, Image: k.image, Tag: k.tag}); err != nil {
			return out, err
		}
		out.TagsRemoved++
	}
	if err := tx.Commit(ctx); err != nil {
		return Repaired{}, err
	}
	if out.Changed() {
		g.log.Info("oci: repaired the image rows from the store", "manifestsAdded", out.ManifestsAdded, "manifestsRemoved", out.ManifestsRemoved, "tagsSet", out.TagsSet, "tagsRemoved", out.TagsRemoved)
	}
	return out, nil
}

// document reads a stored manifest: its bytes and its media type.
func (g *Registry) document(ctx context.Context, k manifestKey) ([]byte, string, error) {
	repo, err := g.repository(ctx, k.repository+"/"+k.image)
	if err != nil {
		return nil, "", err
	}
	ms, err := repo.Manifests(ctx)
	if err != nil {
		return nil, "", err
	}
	m, err := ms.Get(ctx, digest.Digest(k.digest))
	if err != nil {
		return nil, "", err
	}
	mediaType, raw, err := m.Payload()
	return raw, mediaType, err
}

// compare lists the store and the rows.
func (g *Registry) compare(ctx context.Context, q *store.Queries) (difference, error) {
	diff := difference{setTags: map[tagKey]string{}}
	rows, err := q.ListRepositories(ctx)
	if err != nil {
		return diff, err
	}
	hosted := map[string]bool{}
	for _, r := range rows {
		hosted[r.Name] = r.Type == repositories.OCIImages.Key || r.Type == repositories.OCIMirror.Key
	}
	manifests := map[manifestKey]bool{}
	tags := map[tagKey]string{}
	if _, err := g.driver.Stat(ctx, storeRoot+"/repositories"); err == nil {
		enum, ok := g.ns.(distribution.RepositoryEnumerator)
		if !ok {
			return diff, errors.New("oci: the store cannot list its repositories")
		}
		err := enum.Enumerate(ctx, func(name string) error {
			repository, image, ok := split(name)
			if !ok || !hosted[repository] {
				return nil // not served: no row can be made for it
			}
			repo, err := g.repository(ctx, name)
			if err != nil {
				return err
			}
			ms, err := repo.Manifests(ctx)
			if err != nil {
				return err
			}
			if me, ok := ms.(distribution.ManifestEnumerator); ok {
				err := me.Enumerate(ctx, func(d digest.Digest) error {
					manifests[manifestKey{repository, image, d.String()}] = true
					return nil
				})
				if err != nil && !isPathNotFound(err) {
					return err
				}
			}
			all, err := repo.Tags(ctx).All(ctx)
			var unknown distribution.ErrRepositoryUnknown
			if err != nil && !errors.As(err, &unknown) {
				return err
			}
			for _, t := range all {
				desc, err := repo.Tags(ctx).Get(ctx, t)
				if err != nil {
					continue // a tag directory without its link: not a tag
				}
				tags[tagKey{repository, image, t}] = desc.Digest.String()
			}
			return nil
		})
		if err != nil && !isPathNotFound(err) {
			return diff, err
		}
	} else if !isPathNotFound(err) {
		return diff, err
	}

	manifestRows, err := q.OciListAllManifests(ctx)
	if err != nil {
		return diff, err
	}
	have := map[manifestKey]bool{}
	for _, r := range manifestRows {
		k := manifestKey{r.Repository, r.Image, r.Digest}
		have[k] = true
		if !manifests[k] {
			diff.delManifests = append(diff.delManifests, k)
		}
	}
	for k := range manifests {
		if !have[k] {
			diff.addManifests = append(diff.addManifests, k)
		}
	}
	tagRows, err := q.OciListAllTags(ctx)
	if err != nil {
		return diff, err
	}
	seen := map[tagKey]bool{}
	for _, r := range tagRows {
		k := tagKey{r.Repository, r.Image, r.Tag}
		seen[k] = true
		dgst, ok := tags[k]
		switch {
		case !ok:
			diff.delTags = append(diff.delTags, k)
		case dgst != r.Digest:
			diff.setTags[k] = dgst
		}
	}
	for k, dgst := range tags {
		if !seen[k] {
			diff.setTags[k] = dgst
		}
	}
	return diff, nil
}
