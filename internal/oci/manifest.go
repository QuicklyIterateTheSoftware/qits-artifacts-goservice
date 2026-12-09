package oci

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/opencontainers/go-digest"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/ingress"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
)

// The values of the source column.
const (
	SourcePublish  = "publish"  // pushed to this service by a CI run
	SourceUpstream = "upstream" // copied from the Java service on a read; the publisher is not known
	SourceRepair   = "repair"   // found in the store without a row; the publisher is not known
)

// The kinds of a reference.
const (
	KindConfig   = "config"
	KindLayer    = "layer"
	KindManifest = "manifest" // a child of an index
	KindForeign  = "foreign"  // a layer the registry never holds
)

const (
	typeOCIManifest    = "application/vnd.oci.image.manifest.v1+json"
	typeOCIIndex       = "application/vnd.oci.image.index.v1+json"
	typeDockerManifest = "application/vnd.docker.distribution.manifest.v2+json"
	typeDockerList     = "application/vnd.docker.distribution.manifest.list.v2+json"
)

// foreignLayers are layer types whose bytes live elsewhere.
var foreignLayers = map[string]bool{
	"application/vnd.docker.image.rootfs.foreign.diff.tar.gzip":    true,
	"application/vnd.oci.image.layer.nondistributable.v1.tar":      true,
	"application/vnd.oci.image.layer.nondistributable.v1.tar+gzip": true,
	"application/vnd.oci.image.layer.nondistributable.v1.tar+zstd": true,
}

// Ref is one thing a manifest names.
type Ref struct {
	Kind      string
	Digest    string
	Size      int64
	MediaType string
}

// described is what the rows keep of a manifest document.
type described struct {
	mediaType  string
	refs       []Ref
	imageBytes int64
}

// describe reads a manifest document. contentType is the type it was pushed
// or stored with; the document's own mediaType is used when that is empty.
func describe(raw []byte, contentType string) (described, error) {
	var doc struct {
		MediaType string `json:"mediaType"`
		Config    *struct {
			MediaType string `json:"mediaType"`
			Digest    string `json:"digest"`
			Size      int64  `json:"size"`
		} `json:"config"`
		Layers []struct {
			MediaType string `json:"mediaType"`
			Digest    string `json:"digest"`
			Size      int64  `json:"size"`
		} `json:"layers"`
		Manifests []struct {
			MediaType string `json:"mediaType"`
			Digest    string `json:"digest"`
			Size      int64  `json:"size"`
		} `json:"manifests"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return described{}, fmt.Errorf("oci: the manifest is not JSON: %w", err)
	}
	d := described{}
	if mt, _, err := mime.ParseMediaType(contentType); err == nil {
		d.mediaType = mt
	}
	if d.mediaType == "" {
		d.mediaType = doc.MediaType
	}
	index := d.mediaType == typeOCIIndex || d.mediaType == typeDockerList
	if d.mediaType == "" {
		// An OCI document may leave its type out.
		index = doc.Manifests != nil && doc.Layers == nil && doc.Config == nil
		d.mediaType = typeOCIManifest
		if index {
			d.mediaType = typeOCIIndex
		}
	}
	d.imageBytes = int64(len(raw))
	seen := map[string]bool{}
	add := func(kind, dgst string, size int64, mediaType string) {
		if _, err := digest.Parse(dgst); err != nil || size < 0 {
			return // as the Java service: a descriptor it cannot read counts for nothing
		}
		d.refs = append(d.refs, Ref{Kind: kind, Digest: dgst, Size: size, MediaType: mediaType})
		if (kind == KindConfig || kind == KindLayer) && !seen[dgst] {
			seen[dgst] = true
			d.imageBytes += size
		}
	}
	if index {
		for _, m := range doc.Manifests {
			add(KindManifest, m.Digest, m.Size, m.MediaType)
		}
		return d, nil
	}
	if doc.Config != nil {
		add(KindConfig, doc.Config.Digest, doc.Config.Size, doc.Config.MediaType)
	}
	for _, l := range doc.Layers {
		kind := KindLayer
		if foreignLayers[l.MediaType] {
			kind = KindForeign
		}
		add(kind, l.Digest, l.Size, l.MediaType)
	}
	return d, nil
}

// stored is one manifest that reached the store, to be written as rows.
type stored struct {
	repository, image string
	tag               string // "" when stored by digest
	digest            string
	contentType       string
	raw               []byte
	by                *string // the publisher; nil when not known
	source            string
}

// stamp is a time as the rows take it.
func stamp(t time.Time) pgtype.Timestamptz {
	return pgtype.Timestamptz{Time: t.UTC().Truncate(time.Microsecond), Valid: true}
}

// recordIn writes the rows of a stored manifest with db: a transaction.
func (g *Registry) recordIn(ctx context.Context, db store.DBTX, s stored, d described) error {
	q := store.New(db)
	now := stamp(g.now())
	if err := q.OciUpsertManifest(ctx, store.OciUpsertManifestParams{
		Repository: s.repository, Image: s.image, Digest: s.digest, MediaType: d.mediaType,
		SizeBytes: int64(len(s.raw)), ImageBytes: d.imageBytes, PublishedBy: s.by, Source: s.source, Now: now,
	}); err != nil {
		return err
	}
	for i, ref := range d.refs {
		if err := q.OciInsertManifestRef(ctx, store.OciInsertManifestRefParams{
			Repository: s.repository, Image: s.image, Digest: s.digest, Position: int32(i),
			Kind: ref.Kind, RefDigest: ref.Digest, RefSize: ref.Size, MediaType: ref.MediaType,
		}); err != nil {
			return err
		}
	}
	if s.tag == "" {
		return nil
	}
	return q.OciUpsertTag(ctx, store.OciUpsertTagParams{
		Repository: s.repository, Image: s.image, Tag: s.tag, Digest: s.digest,
		PublishedBy: s.by, Source: s.source, Now: now,
	})
}

// recordOn writes the rows in one transaction on the connection that holds
// the store lock.
func (g *Registry) recordOn(ctx context.Context, conn *pgxpool.Conn, s stored) error {
	d, err := describe(s.raw, s.contentType)
	if err != nil {
		return err
	}
	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	if err := g.recordIn(ctx, tx, s, d); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// putManifest is PUT /v2/<name>/manifests/<ref>. The guard let only a CI
// run in. Distribution checks and stores the manifest; this handler adds
// the size cap, the store lock and the rows.
func (g *Registry) putManifest(w http.ResponseWriter, r *http.Request, rt route) {
	limit := g.limits.OCIManifest
	tooLarge := func() {
		httpkit.Close(w)
		writeError(w, http.StatusRequestEntityTooLarge, "SIZE_INVALID", "the manifest exceeds "+strconv.FormatInt(limit, 10)+" bytes", nil)
	}
	if r.ContentLength > limit {
		tooLarge()
		return
	}
	// Read the body before the lock: a slow client must not hold it.
	raw, err := io.ReadAll(io.LimitReader(httpkit.Upload(w, r, g.idle), limit+1))
	switch {
	case err != nil:
		if httpkit.UploadFailure(w, err) {
			return
		}
		writeError(w, http.StatusBadRequest, "MANIFEST_INVALID", "the manifest could not be read: the upload stopped", nil)
		return
	case int64(len(raw)) > limit:
		tooLarge()
		return
	}
	ctx := r.Context()
	conn, release, err := g.lockStore(ctx, true)
	if err != nil {
		g.unavailable(w, "manifest PUT", err)
		return
	}
	defer release()
	if _, err := digest.Parse(rt.ref); err != nil {
		// A copy from the Java service must not set this tag back.
		unlock, err := g.lockTag(ctx, conn, rt.name, rt.ref)
		if err != nil {
			g.unavailable(w, "manifest PUT", err)
			return
		}
		defer unlock()
	}

	r.Body = io.NopCloser(bytes.NewReader(raw))
	r.ContentLength = int64(len(raw))
	held := &heldWriter{ResponseWriter: w}
	g.app.ServeHTTP(held, r)
	if held.status != http.StatusCreated {
		held.release()
		return
	}
	repository, image, _ := split(rt.name)
	s := stored{
		repository: repository, image: image, digest: w.Header().Get("Docker-Content-Digest"),
		contentType: r.Header.Get("Content-Type"), raw: raw, source: SourcePublish,
	}
	if _, err := digest.Parse(rt.ref); err != nil {
		s.tag = rt.ref
	}
	if p := ingress.Publisher(ctx); p != nil {
		s.by = &p.Subject
	}
	// The store has the manifest. The rows must follow, also when the
	// client has gone away in the meantime.
	if err := g.recordOn(context.WithoutCancel(ctx), conn, s); err != nil {
		// The files are the truth, so the image is there; but the push is
		// not a success without its rows. The same push again writes them,
		// and so does the repair at the next start.
		g.log.Error("oci: a manifest is stored, but its rows could not be written", "name", rt.name, "reference", rt.ref, "digest", s.digest, "error", err)
		w.Header().Del("Location")
		w.Header().Del("Docker-Content-Digest")
		w.Header().Set("Retry-After", "5")
		writeError(w, http.StatusServiceUnavailable, "UNAVAILABLE", "the manifest is stored, but the registry's database did not take its record; push again", nil)
		return
	}
	held.release()
}

// unavailable answers a write that could not get the store lock.
func (g *Registry) unavailable(w http.ResponseWriter, what string, err error) {
	g.log.Warn("oci: "+what+" could not take the store lock", "error", err)
	httpkit.Close(w)
	w.Header().Set("Retry-After", "5")
	message := "the registry's database could not be reached; retry"
	if errors.Is(err, errLockTimeout) {
		message = "the registry is being swept; retry"
	}
	writeError(w, http.StatusServiceUnavailable, "UNAVAILABLE", message, nil)
}

// readManifest is GET and HEAD /v2/<name>/manifests/<ref>.
func (g *Registry) readManifest(w http.ResponseWriter, r *http.Request, rt route) {
	ctx := r.Context()
	if g.up.Enabled() {
		if repo, err := g.repository(ctx, rt.name); err == nil && !manifestIsLocal(ctx, repo, rt.ref) {
			check := r.Method == http.MethodHead && pusher(r)
			from := r
			if check {
				// The check before a push waits for the Java service only
				// this long.
				bounded, cancel := context.WithTimeout(upstream.Listing(ctx), probeTimeout)
				defer cancel()
				from = r.WithContext(bounded)
			}
			err := g.copyManifest(from, repo, rt)
			switch {
			case err == nil, errors.Is(err, upstream.ErrNotFound), errors.Is(err, upstream.ErrOff):
				// Copied, or absent there too: distribution answers.
			case check:
				// The check before a push. A Java service that is slow or
				// down must not fail the push: absent, so the run pushes.
				g.log.Warn("oci: the Java service could not be asked for a manifest; answering a CI run's HEAD as absent", "name", rt.name, "reference", rt.ref, "error", err)
			default:
				g.upstreamError(w, r, err)
				return
			}
		}
	}
	c := r.Clone(ctx)
	c.Header.Set("Accept", manifestTypes)
	sw := &statusWriter{ResponseWriter: w}
	g.app.ServeHTTP(sw, c)
	if sw.status == http.StatusOK {
		g.touchRows(ctx, rt, w.Header().Get("Docker-Content-Digest"))
	}
}

// touchRows moves accessed_at of a manifest that was read, and of the tag
// it was read by: at most once an hour each (the query holds the window).
func (g *Registry) touchRows(ctx context.Context, rt route, dgst string) {
	repository, image, _ := split(rt.name)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	q, now := g.queries(), stamp(g.now())
	var err error
	if dgst != "" {
		err = q.OciTouchManifest(ctx, store.OciTouchManifestParams{Repository: repository, Image: image, Digest: dgst, Now: now})
	}
	if _, bad := digest.Parse(rt.ref); bad != nil && err == nil {
		err = q.OciTouchTag(ctx, store.OciTouchTagParams{Repository: repository, Image: image, Tag: rt.ref, Now: now})
	}
	if err != nil {
		g.log.Debug("oci: could not note a manifest read", "name", rt.name, "error", err)
	}
}
