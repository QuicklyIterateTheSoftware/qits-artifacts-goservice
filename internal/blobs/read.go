package blobs

import (
	"context"
	"errors"
	"net/http"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
)

const cacheForever = "public, max-age=31536000, immutable"

// read is GET and HEAD /artifacts/api/repositories/{repo}/blobs/{id}: the
// whole file, always 200. No Range, no ETag, no conditional answer.
func (h *handlers) read(w http.ResponseWriter, r *http.Request) {
	d, ctx := h.d, r.Context()
	repo, ok := h.findRepository(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	missing := func() { message(w, http.StatusNotFound, "No such blob in repository "+repo.Name+": "+id) }
	// A malformed id is "not found", never an error.
	if !blobID.MatchString(id) {
		missing()
		return
	}
	path, err := pathOf(repo.Name, id)
	if err != nil {
		missing()
		return
	}
	f, row, err := d.Files.Open(ctx, path)
	switch {
	case errors.Is(err, files.ErrNotFound):
		h.copyFromJava(w, r, repo, id, path, missing)
		return
	case errors.Is(err, blobfs.ErrNotFound):
		// The row is there and the file is not.
		d.Log.Error("a blob's file is gone", "path", path)
		message(w, http.StatusNotFound, "No such blob: "+id)
		return
	case err != nil:
		h.fail(w, "opening blob "+id, err)
		return
	}
	defer f.Close()

	// Last access, before the answer, at most one write an hour.
	now := d.Clock().UTC().Truncate(time.Microsecond)
	if err := d.Queries().BlobsTouchRecords(ctx, store.BlobsTouchRecordsParams{Repository: repo.Name, BlobID: id, Now: timestamp(now)}); err != nil {
		d.Log.Warn("touching a blob's records failed", "error", err)
	}
	if err := d.Files.Touch(ctx, path); err != nil {
		d.Log.Warn("touching a blob's file row failed", "error", err)
	}
	if row.ContentType != nil {
		w.Header().Set("Content-Type", *row.ContentType)
	}
	w.Header().Set("Cache-Control", cacheForever)
	_ = httpkit.SendFile(w, r, http.StatusOK, f, row.SizeBytes, d.Config.DownloadStallTimeout)
}

// copyFromJava serves a blob that is not here from the Java service and
// keeps what a GET served. This is the one upstream call of the read route.
func (h *handlers) copyFromJava(w http.ResponseWriter, r *http.Request, repo store.Repository, id, path string, missing func()) {
	d := h.d
	p := profileOf(repo.Type)
	if p.maxBytes == 0 || !d.Upstream.Enabled() {
		missing() // only the ci-* types hold blobs
		return
	}
	// SHA256: a body that is not the blob it is named after is not stored
	// and not served to its end.
	opts := blobfs.WriteOptions{MaxBytes: p.maxBytes, SHA256: id}
	err := d.Upstream.Relay(w, r, r.URL.EscapedPath(), opts, nil, func(got *upstream.Fetched) error {
		// The client has its bytes; keep the copy even if it hangs up now.
		ctx, cancel := upstream.Keeping(r)
		defer cancel()
		return keepJavaBlob(ctx, d, repo.Name, path, got)
	})
	switch {
	case err == nil, errors.Is(err, upstream.ErrServed):
	case errors.Is(err, upstream.ErrNotFound), errors.Is(err, upstream.ErrOff):
		missing()
	default:
		upstream.WriteError(w, err)
	}
}

// keepJavaBlob stores a blob that came from the Java service, with its
// stored_file row. The same bytes here already: nothing changes. The read
// route and Import both store through it.
func keepJavaBlob(ctx context.Context, d *app.Deps, repository, path string, got *upstream.Fetched) error {
	_, _, err := d.Files.Publish(ctx, got.Temp, files.New{
		Path: path, Repository: repository, ContentType: got.Header.Get("Content-Type"), Source: files.SourceUpstream,
	}, nil)
	return err
}
