package oci

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync/atomic"

	"github.com/opencontainers/go-digest"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
)

// upload is POST, PATCH and PUT on the blob upload routes. The guard let
// only a CI run in. Distribution does the work; this handler adds:
//
//   - the layer cap: one upload session takes at most Limits.OCILayer bytes
//     (413 SIZE_INVALID, and the session is dropped, as in the Java service);
//   - the upload idle timeout on the body;
//   - the mount rule: the source of a cross-repository mount must be an
//     image of an OCI repository, else the request is a plain session start;
//   - a touch of a mounted blob (see lock.go);
//   - the monolithic upload: a POST with ?digest= is the whole blob
//     (monolithic, below). Distribution alone opens a session and leaves
//     the body unread.
//
// These requests never ask the Java service: a publish does not go upstream.
func (g *Registry) upload(w http.ResponseWriter, r *http.Request, rt route) {
	ctx := r.Context()
	if r.Method == http.MethodPost {
		q := r.URL.Query()
		if rt.uuid == "" && q.Has("digest") && !q.Has("mount") {
			g.monolithic(w, r, rt, q.Get("digest"))
			return
		}
		mount, from := q.Get("mount"), q.Get("from")
		if mount != "" && from != "" && !g.mountable(ctx, from) {
			// The caller may read every image, so there is no right to
			// check; but the source must be an image this registry serves.
			q.Del("mount")
			q.Del("from")
			c := r.Clone(ctx)
			c.URL.RawQuery = q.Encode()
			r, mount = c, ""
		}
		sw := &statusWriter{ResponseWriter: w}
		g.app.ServeHTTP(sw, r)
		if sw.status == http.StatusCreated && mount != "" {
			if dgst, err := digest.Parse(mount); err == nil {
				g.touch(dgst)
			}
		}
		return
	}

	limit := g.limits.OCILayer
	var written int64
	if rt.uuid != "" {
		written = g.uploaded(ctx, rt)
	}
	refuse := func(w http.ResponseWriter) {
		httpkit.Close(w)
		writeError(w, http.StatusRequestEntityTooLarge, "SIZE_INVALID", httpkit.CapMessage(limit), nil)
	}
	if written+max(r.ContentLength, 0) > limit {
		g.cancelUpload(ctx, rt)
		refuse(w)
		return
	}
	body := &cappedBody{src: httpkit.Upload(w, r, g.idle), closer: r.Body, left: limit - written}
	r.Body = body
	cw := &capWriter{ResponseWriter: w, over: &body.over, refuse: refuse}
	g.app.ServeHTTP(cw, r)
	if body.over.Load() {
		g.cancelUpload(ctx, rt)
	}
}

// monolithic is POST /v2/<name>/blobs/uploads/?digest=<digest>: the body is
// the whole blob. The answers are the Java service's:
//
//	201  stored; Location and Docker-Content-Digest name the digest as sent
//	400  DIGEST_INVALID: the digest is not sha256:<64 hex>, or the body does
//	     not hash to it (an empty body hashes to the digest of nothing)
//	413  SIZE_INVALID: over the layer cap
//
// The body is staged on the volume first, with the cap and the idle
// timeout, and is hashed there. Only a body that hashes to the digest goes
// into the store, through the same writer as a copied blob (storeBlob). A
// refused upload leaves nothing; the Java service kept wrong bytes under
// their real digest, which no client could see. Like every blob upload it
// takes no store lock (lock.go).
func (g *Registry) monolithic(w http.ResponseWriter, r *http.Request, rt route, claimed string) {
	ctx := r.Context()
	dgst, err := digest.Parse(claimed)
	if err != nil || dgst.Algorithm() != digest.SHA256 {
		httpkit.Close(w)
		writeError(w, http.StatusBadRequest, "DIGEST_INVALID", "digest is not a well-formed sha256 digest", map[string]any{"digest": claimed})
		return
	}
	limit := g.limits.OCILayer
	tooLarge := func() {
		httpkit.Close(w)
		writeError(w, http.StatusRequestEntityTooLarge, "SIZE_INVALID", httpkit.CapMessage(limit), nil)
	}
	if r.ContentLength > limit {
		tooLarge()
		return
	}
	temp, err := g.volume.Stage(ctx, httpkit.Upload(w, r, g.idle), blobfs.WriteOptions{MaxBytes: limit})
	var over *blobfs.TooLargeError
	switch {
	case err == nil:
	case httpkit.UploadFailure(w, err): // the bare 413 of the global ceiling
		return
	case errors.As(err, &over):
		tooLarge()
		return
	default:
		writeError(w, http.StatusBadRequest, "BLOB_UPLOAD_INVALID", "upload stream failed: "+err.Error(), nil)
		return
	}
	defer temp.Discard()
	if actual := temp.SHA256(); actual != dgst.Encoded() {
		writeError(w, http.StatusBadRequest, "DIGEST_INVALID", "uploaded content does not match the claimed digest",
			map[string]any{"expected": claimed, "actual": "sha256:" + actual})
		return
	}
	repo, err := g.repository(ctx, rt.name)
	if err == nil {
		err = g.storeBlob(ctx, repo, dgst, temp)
	}
	if err != nil {
		g.log.Error("oci: a monolithic upload could not be stored", "name", rt.name, "digest", claimed, "error", err)
		writeError(w, http.StatusInternalServerError, "UNKNOWN", "the blob could not be stored", nil)
		return
	}
	// The blob may have been here already, and old: keep the sweep away
	// from it until the manifest that names it arrives.
	g.touch(dgst)
	h := w.Header()
	h.Set("Location", Mount+"/"+rt.name+"/blobs/"+claimed)
	h.Set("Docker-Content-Digest", claimed)
	h.Set("Docker-Distribution-Api-Version", "registry/2.0")
	h.Set("Content-Length", "0")
	w.WriteHeader(http.StatusCreated)
}

// mountable reports whether from is an image name of an OCI repository.
func (g *Registry) mountable(ctx context.Context, from string) bool {
	repository, _, ok := split(from)
	if !ok {
		return false
	}
	_, err := repositories.Find(ctx, g.db, repository, repositories.OCIImages)
	return err == nil
}

// uploaded is how many bytes an upload session holds already.
func (g *Registry) uploaded(ctx context.Context, rt route) int64 {
	info, err := g.driver.Stat(ctx, storeRoot+"/repositories/"+rt.name+"/_uploads/"+rt.uuid+"/data")
	if err != nil {
		return 0
	}
	return info.Size()
}

// cancelUpload drops a session and its bytes.
func (g *Registry) cancelUpload(ctx context.Context, rt route) {
	if rt.uuid == "" {
		return
	}
	ctx = context.WithoutCancel(ctx)
	repo, err := g.repository(ctx, rt.name)
	if err != nil {
		return
	}
	bw, err := repo.Blobs(ctx).Resume(ctx, rt.uuid)
	if err != nil {
		return
	}
	_ = bw.Cancel(ctx)
	_ = bw.Close()
}

var errOverCap = errors.New("oci: the upload is over the layer cap")

// cappedBody fails the read that passes the cap.
type cappedBody struct {
	src    io.Reader
	closer io.Closer
	left   int64
	over   atomic.Bool
}

func (c *cappedBody) Read(p []byte) (int, error) {
	if c.over.Load() {
		return 0, errOverCap
	}
	n, err := c.src.Read(p)
	c.left -= int64(n)
	if c.left < 0 {
		c.over.Store(true)
		return 0, errOverCap
	}
	return n, err
}

func (c *cappedBody) Close() error { return c.closer.Close() }

// capWriter replaces distribution's answer to a failed body read (a 500)
// by the 413 of the cap, when the cap was what failed it.
type capWriter struct {
	http.ResponseWriter
	over    *atomic.Bool
	refuse  func(http.ResponseWriter)
	refused bool
}

func (c *capWriter) WriteHeader(code int) {
	if c.refused {
		return
	}
	if c.over.Load() {
		c.refused = true
		h := c.ResponseWriter.Header()
		for _, name := range []string{"Location", "Range", "Docker-Upload-Uuid", "Docker-Content-Digest", "Content-Length"} {
			h.Del(name)
		}
		c.refuse(c.ResponseWriter)
		return
	}
	c.ResponseWriter.WriteHeader(code)
}

func (c *capWriter) Write(b []byte) (int, error) {
	if c.refused {
		return len(b), nil
	}
	if c.over.Load() {
		c.WriteHeader(http.StatusRequestEntityTooLarge)
		return len(b), nil
	}
	return c.ResponseWriter.Write(b)
}

func (c *capWriter) Unwrap() http.ResponseWriter { return c.ResponseWriter }
