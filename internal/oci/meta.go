package oci

import (
	"context"
	"sort"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

// The reads below are for the explorer and the GC. They read the rows; the
// rows follow the store (package comment). Sizes are computed as the Java
// service does: from the size fields of the manifest documents, each digest
// counted once.

// Image is one image of a repository.
type Image struct {
	// Name is the image name without the repository.
	Name          string
	TagCount      int64
	ManifestCount int64
	// SizeBytes is every blob the image's manifests reach, counted once.
	SizeBytes int64
}

// Tag is one tag of an image.
type Tag struct {
	Tag    string
	Digest string
	// SizeBytes is the footprint of the manifest the tag names; 0 when the
	// manifest has no row.
	SizeBytes int64
	// UpdatedAt is when the tag last came to name a digest.
	UpdatedAt  time.Time
	AccessedAt *time.Time
	// ManifestCreatedAt is when the image first got that manifest; zero
	// when the manifest has no row.
	ManifestCreatedAt time.Time
	// PublishedBy is the token subject of the CI run that set the tag; nil
	// when not known (Source is then 'upstream' or 'repair').
	PublishedBy *string
	Source      string
}

// Manifest is one manifest of an image, tagged or not.
type Manifest struct {
	Digest    string
	MediaType string
	// DocumentBytes is the manifest document itself.
	DocumentBytes int64
	// SizeBytes is the footprint: the document, its config and layers and,
	// for an index, the footprints of its children. Each digest once.
	SizeBytes   int64
	CreatedAt   time.Time
	PushedAt    time.Time
	AccessedAt  *time.Time
	PublishedBy *string
	Source      string
	// Tags are the tags that name this digest, ascending.
	Tags []string
	// Refs is what the document names, in its order.
	Refs []Ref
	// Blobs is the footprint as digests with sizes: what must stay on the
	// volume while this manifest stays. Foreign layers are not in it.
	Blobs map[string]int64
}

func timeOf(t pgtype.Timestamptz) time.Time { return t.Time.UTC() }

func timePtr(t pgtype.Timestamptz) *time.Time {
	if !t.Valid {
		return nil
	}
	u := t.Time.UTC()
	return &u
}

// footprints computes what each manifest of one image reaches.
type footprints struct {
	docs map[string]int64 // manifest digest -> document size
	refs map[string][]Ref // manifest digest -> what it names
	memo map[string]map[string]int64
}

func newFootprints(manifests []store.OciManifest, refs []store.OciManifestRef) *footprints {
	f := &footprints{docs: map[string]int64{}, refs: map[string][]Ref{}, memo: map[string]map[string]int64{}}
	for _, m := range manifests {
		f.docs[m.Digest] = m.SizeBytes
	}
	for _, r := range refs {
		f.refs[r.Digest] = append(f.refs[r.Digest], Ref{Kind: r.Kind, Digest: r.RefDigest, Size: r.RefSize, MediaType: r.MediaType})
	}
	return f
}

// of returns the blobs a manifest reaches, itself included. A child of an
// index that has no row of its own (not pushed, or not copied yet) counts
// for nothing, as in the Java service.
func (f *footprints) of(dgst string) map[string]int64 {
	if got, ok := f.memo[dgst]; ok {
		return got
	}
	out := map[string]int64{}
	f.memo[dgst] = out // also ends a cycle
	size, ok := f.docs[dgst]
	if !ok {
		return out
	}
	out[dgst] = size
	for _, r := range f.refs[dgst] {
		switch r.Kind {
		case KindConfig, KindLayer:
			out[r.Digest] = r.Size
		case KindManifest:
			for d, s := range f.of(r.Digest) {
				out[d] = s
			}
		}
	}
	return out
}

func sum(blobs map[string]int64) (n int64) {
	for _, s := range blobs {
		n += s
	}
	return n
}

// Images lists the images of a repository, by name: the distinct names its
// manifests have.
func (g *Registry) Images(ctx context.Context, repository string) ([]Image, error) {
	q := g.queries()
	manifests, err := q.OciListRepositoryManifests(ctx, repository)
	if err != nil {
		return nil, err
	}
	tags, err := q.OciListRepositoryTags(ctx, repository)
	if err != nil {
		return nil, err
	}
	refs, err := q.OciListRepositoryRefs(ctx, repository)
	if err != nil {
		return nil, err
	}
	byImage := map[string][]store.OciManifest{}
	for _, m := range manifests {
		byImage[m.Image] = append(byImage[m.Image], m)
	}
	refsOf := map[string][]store.OciManifestRef{}
	for _, r := range refs {
		refsOf[r.Image] = append(refsOf[r.Image], r)
	}
	tagCount := map[string]int64{}
	for _, t := range tags {
		tagCount[t.Image]++
	}
	out := make([]Image, 0, len(byImage))
	for name, ms := range byImage {
		f := newFootprints(ms, refsOf[name])
		union := map[string]int64{}
		for _, m := range ms {
			for d, s := range f.of(m.Digest) {
				union[d] = s
			}
		}
		out = append(out, Image{Name: name, TagCount: tagCount[name], ManifestCount: int64(len(ms)), SizeBytes: sum(union)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// load reads the rows of one image.
func (g *Registry) load(ctx context.Context, repository, image string) ([]store.OciManifest, []store.OciTag, *footprints, error) {
	q := g.queries()
	manifests, err := q.OciListManifests(ctx, store.OciListManifestsParams{Repository: repository, Image: image})
	if err != nil {
		return nil, nil, nil, err
	}
	tags, err := q.OciListTags(ctx, store.OciListTagsParams{Repository: repository, Image: image})
	if err != nil {
		return nil, nil, nil, err
	}
	refs, err := q.OciListRefs(ctx, store.OciListRefsParams{Repository: repository, Image: image})
	if err != nil {
		return nil, nil, nil, err
	}
	return manifests, tags, newFootprints(manifests, refs), nil
}

// Tags lists the tags of one image, ascending. An image nobody pushed has none.
func (g *Registry) Tags(ctx context.Context, repository, image string) ([]Tag, error) {
	manifests, tags, f, err := g.load(ctx, repository, image)
	if err != nil {
		return nil, err
	}
	created := map[string]time.Time{}
	for _, m := range manifests {
		created[m.Digest] = timeOf(m.CreatedAt)
	}
	out := make([]Tag, 0, len(tags))
	for _, t := range tags {
		out = append(out, Tag{
			Tag: t.Tag, Digest: t.Digest, SizeBytes: sum(f.of(t.Digest)),
			UpdatedAt: timeOf(t.UpdatedAt), AccessedAt: timePtr(t.AccessedAt), ManifestCreatedAt: created[t.Digest],
			PublishedBy: t.PublishedBy, Source: t.Source,
		})
	}
	return out, nil
}

// Manifests lists the manifests of one image by digest, tagged or not.
func (g *Registry) Manifests(ctx context.Context, repository, image string) ([]Manifest, error) {
	manifests, tags, f, err := g.load(ctx, repository, image)
	if err != nil {
		return nil, err
	}
	named := map[string][]string{}
	for _, t := range tags { // ascending already
		named[t.Digest] = append(named[t.Digest], t.Tag)
	}
	out := make([]Manifest, 0, len(manifests))
	for _, m := range manifests {
		blobs := f.of(m.Digest)
		tagsOf := named[m.Digest]
		if tagsOf == nil {
			tagsOf = []string{}
		}
		out = append(out, Manifest{
			Digest: m.Digest, MediaType: m.MediaType, DocumentBytes: m.SizeBytes, SizeBytes: sum(blobs),
			CreatedAt: timeOf(m.CreatedAt), PushedAt: timeOf(m.PushedAt), AccessedAt: timePtr(m.AccessedAt),
			PublishedBy: m.PublishedBy, Source: m.Source, Tags: tagsOf, Refs: f.refs[m.Digest], Blobs: blobs,
		})
	}
	return out, nil
}

// Usage gives a repository's figures in GET /artifacts/api/repositories:
// its images, and the bytes its manifests reach, each digest once. It is
// the app.Counter of the OCI_IMAGES type.
func (g *Registry) Usage(ctx context.Context, repository string) (items, sizeBytes int64, err error) {
	q := g.queries()
	if items, err = q.OciCountImages(ctx, repository); err != nil {
		return 0, 0, err
	}
	sizeBytes, err = q.OciRepositoryBytes(ctx, repository)
	return items, sizeBytes, err
}
