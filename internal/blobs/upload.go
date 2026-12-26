package blobs

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
	"qits.wohlben.eu/qits-integrations-golib/auth"
)

// upload is POST /artifacts/api/repositories/{repo}/blobs. The checks run
// in the Java service's order (14.1.1), all of them before the body is
// stored; the body streams to the volume and is never held in memory.
func (h *handlers) upload(w http.ResponseWriter, r *http.Request) {
	d, ctx := h.d, r.Context()
	refuse := func(status int, text string) {
		httpkit.Close(w) // the client may still be sending the body
		message(w, status, text)
	}
	meta := httpkit.MetaHeaders(r)
	if text := httpkit.CheckMeta(meta); text != "" {
		refuse(http.StatusBadRequest, text)
		return
	}
	repo, ok := h.findRepository(w, r)
	if !ok {
		return
	}
	if _, known := repositories.TypeOf(repo.Type); !known {
		refuse(http.StatusBadRequest, fmt.Sprintf("Unknown repository type: %s (registered: %s)", repo.Type, registeredKeys()))
		return
	}
	p := profileOf(repo.Type)

	body := bufio.NewReaderSize(httpkit.Upload(w, r, d.Config.UploadIdleTimeout), 4096)
	head, err := body.Peek(sniffBytes)
	if err != nil && !errors.Is(err, io.EOF) {
		h.uploadFailed(w, err)
		return
	}
	head = append([]byte(nil), head...)

	media := sniff(head, r.Header.Get("Content-Type"))
	if media == "" {
		refuse(http.StatusBadRequest, "Could not determine media type (no magic-byte signature and no usable Content-Type)")
		return
	}
	if !p.accepts(media) {
		refuse(http.StatusBadRequest, fmt.Sprintf("Media type %s is not accepted by a %s repository (allowed: [%s])",
			media, repo.Type, strings.Join(p.media, ", ")))
		return
	}
	values := map[string]string{}
	for _, m := range meta {
		values[m.Key] = m.Value
	}
	for _, key := range p.required {
		if strings.TrimSpace(values[key]) == "" {
			refuse(http.StatusBadRequest, fmt.Sprintf("Missing required metadata key for a %s upload: %s", repo.Type, key))
			return
		}
	}
	if media == "image/png" {
		cw, okW := javaInt(values["media.resolution.width"])
		ch, okH := javaInt(values["media.resolution.height"])
		if pw, ph, okP := pngSize(head); okW && okH && okP && (pw != cw || ph != ch) {
			refuse(http.StatusBadRequest, fmt.Sprintf("PNG dimensions %dx%d do not match the supplied media.resolution %dx%d", pw, ph, cw, ch))
			return
		}
	}

	temp, err := d.Volume.Stage(ctx, body, blobfs.WriteOptions{MaxBytes: p.maxBytes})
	if err != nil {
		h.uploadFailed(w, err)
		return
	}
	defer temp.Discard()
	id := temp.SHA256()
	path, err := pathOf(repo.Name, id)
	if err != nil {
		h.fail(w, r, "building the blob path", err)
		return
	}
	q := d.Queries()
	existing, err := q.BlobsHashStored(ctx, id)
	if err != nil {
		h.fail(w, r, "looking for the blob", err)
		return
	}
	publisher := ""
	if c := auth.ClaimsFrom(ctx); c != nil {
		publisher = c.Subject
	}
	outcome, _, err := d.Files.Publish(ctx, temp, files.New{Path: path, Repository: repo.Name, ContentType: media, PublishedBy: publisher, SameIsUse: true}, nil)
	if err != nil {
		h.fail(w, r, "storing blob "+id, err)
		return
	}
	existing = existing || outcome == files.Same

	// The record, in its own short step after the bytes, as the Java
	// service does: when it fails, the file stays without a record.
	now := d.Clock().UTC().Truncate(time.Microsecond)
	values["mediatype"] = media
	values["created-at"] = httpkit.Instant(now)
	raw, _ := json.Marshal(values)
	err = q.BlobsInsertRecord(ctx, store.BlobsInsertRecordParams{
		ID: newRowID(now), Repository: repo.Name, BlobID: id, Mediatype: media,
		SizeBytes: temp.Size(), CreatedAt: timestamp(now), Meta: raw,
	})
	if err != nil {
		h.fail(w, r, "recording blob "+id, err)
		return
	}
	writeJSON(w, http.StatusCreated, struct {
		ID       string `json:"id"`
		Existing bool   `json:"existing"`
	}{id, existing})
}

// uploadFailed answers a body that could not be read: the bare 413 of the
// global ceiling, the 413 with the type's cap, or the Java service's 500.
func (h *handlers) uploadFailed(w http.ResponseWriter, err error) {
	var tooLarge *blobfs.TooLargeError
	switch {
	case httpkit.UploadFailure(w, err):
	case errors.As(err, &tooLarge):
		message(w, http.StatusRequestEntityTooLarge, httpkit.CapMessage(tooLarge.Limit))
	default:
		h.d.Log.Warn("a blob upload did not complete", "error", err)
		message(w, http.StatusInternalServerError, "Failed to read upload")
	}
}
