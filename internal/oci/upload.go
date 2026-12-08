package oci

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync/atomic"

	"github.com/opencontainers/go-digest"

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
//   - a touch of a mounted blob (see lock.go).
//
// These requests never ask the Java service: a publish does not go upstream.
func (g *Registry) upload(w http.ResponseWriter, r *http.Request, rt route) {
	ctx := r.Context()
	if r.Method == http.MethodPost {
		q := r.URL.Query()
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
