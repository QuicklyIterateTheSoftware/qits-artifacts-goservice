package huggingface

import (
	"context"
	"errors"
	"net/http"
	"path"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/fill"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

// known is for a HEAD whose answer was stored, but not the file.
const known fill.Origin = "known"

// find returns where the file is on the volume, fetched or not, and its size.
func (h *handler) find(ctx context.Context, c commit, name string) (store.HfGetFileRow, fill.Origin, error) {
	return load(ctx, h, "file "+c.repository+"/"+c.model+"@"+c.id+" "+name, func(ctx context.Context) (store.HfGetFileRow, fill.Origin, error) {
		row, err := h.d.Queries().HfGetFile(ctx, store.HfGetFileParams{
			Repository: c.repository, Model: c.model, CommitID: c.id, Path: name,
		})
		if !errors.Is(err, pgx.ErrNoRows) {
			return row, fill.Hit, err
		}
		info, err := h.describe(ctx, c, name)
		if err != nil {
			return row, "", err
		}
		blob, err := repositories.Path(repositories.HuggingFaceProxy, c.repository, "blobs", info.digest[:2], info.digest)
		if err != nil {
			return row, "", err
		}
		return store.HfGetFileRow{Blob: blob, SizeBytes: info.size}, fill.Fill, h.save(ctx, c, func(q *store.Queries) error {
			return q.HfUpsertFile(ctx, store.HfUpsertFileParams{
				Repository: c.repository, Model: c.model, CommitID: c.id, Path: name, Blob: blob, SizeBytes: info.size,
			})
		})
	})
}

func (h *handler) file(w http.ResponseWriter, r *http.Request, repository, model, revision, name string) error {
	ctx := r.Context()
	if err := h.check(ctx, repository, model, revision, name); err != nil {
		return err
	}
	c, origin, err := h.commitOf(ctx, repository, model, revision)
	if err != nil {
		return err
	}
	row, found, err := h.find(ctx, c, name)
	if err != nil {
		var no *refused
		if errors.As(err, &no) && no.code == "EntryNotFound" {
			// With the commit the client remembers that there is no such file.
			w.Header().Set("X-Repo-Commit", c.id)
		}
		return err
	}
	origin = first(origin, found)
	if row.SizeBytes > h.d.Config.Limits.HuggingFaceFile {
		return errTooLarge
	}

	header := w.Header()
	digest := path.Base(row.Blob)
	etag, size := `"`+digest+`"`, strconv.FormatInt(row.SizeBytes, 10)
	setHeaders := func() {
		header.Set("ETag", etag)
		header.Set("X-Repo-Commit", c.id)
		header.Set("X-Linked-Etag", etag)
		header.Set("X-Linked-Size", size)
		header.Set("Content-Type", "application/octet-stream")
		if revision == c.id {
			header.Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			header.Set("Cache-Control", "no-cache")
		}
	}
	notModified := strings.Contains(r.Header.Get("If-None-Match"), etag)
	if notModified || r.Method == http.MethodHead {
		stored := known
		switch _, err := h.d.Files.Get(ctx, row.Blob); {
		case err == nil:
			stored = fill.Hit
			if err := h.d.Files.Touch(ctx, row.Blob); err != nil {
				h.d.Log.Warn("huggingface: the access time was not written", "path", row.Blob, "error", err)
			}
		case !errors.Is(err, files.ErrNotFound):
			return err
		}
		setHeaders()
		h.answered(r, c, first(origin, stored))
		if notModified {
			w.WriteHeader(http.StatusNotModified)
			return nil
		}
		header.Set("Accept-Ranges", "bytes")
		header.Set("Content-Length", size)
		w.WriteHeader(http.StatusOK)
		return nil
	}

	want := fill.SHA256(digest)
	if len(digest) == 40 {
		want = fill.GitBlob(digest)
	}
	blob, err := h.fills.Open(ctx, fill.Spec{
		File:     files.New{Path: row.Blob, Repository: repository, ContentType: "application/octet-stream"},
		Digest:   want,
		Size:     row.SizeBytes,
		MaxBytes: h.d.Config.Limits.HuggingFaceFile,
		// From the start each time: the redirect goes to a URL that runs out.
		Get: func(ctx context.Context, header http.Header) (*http.Response, error) {
			return h.follow(ctx, http.MethodGet, h.fileURL(c, name), header, nil)
		},
	})
	if err != nil {
		return err
	}
	defer blob.Close()
	setHeaders()
	h.answered(r, c, first(origin, blob.Origin()))
	if err := blob.Serve(w, r, h.d.Config.DownloadStallTimeout); err != nil {
		// The error answer must not be taken for the file.
		for _, name := range []string{"ETag", "Cache-Control", "X-Repo-Commit", "X-Linked-Etag", "X-Linked-Size"} {
			header.Del(name)
		}
		return err
	}
	return nil
}
