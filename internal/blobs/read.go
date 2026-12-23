package blobs

import (
	"errors"
	"net/http"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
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
		missing()
		return
	case errors.Is(err, blobfs.ErrNotFound):
		// The row is there and the file is not.
		d.Log.Error("a blob's file is gone", "path", path)
		message(w, http.StatusNotFound, "No such blob: "+id)
		return
	case err != nil:
		h.fail(w, r, "opening blob "+id, err)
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
