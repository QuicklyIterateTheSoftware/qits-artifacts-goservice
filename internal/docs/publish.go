package docs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/ingress"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

// publish is PUT of a version, whole or not at all: from a .tar.gz, or from a
// list of files that ci-baselines holds (list.go). The guard has already let
// only a CI run in.
//
// The order of the checks is the Java service's, so a bad request gets the
// same answer: repository, metadata headers, the upload and the archive,
// "no files", then "already published" (409, also for the same bytes). A list
// looks for its files after the 409: a published version needs them no more.
func (h *handler) publish(w http.ResponseWriter, r *http.Request, repository, name, version string) {
	d, ctx := h.d, r.Context()
	if !h.repository(w, r, repository) {
		return
	}
	refuse := func(status int, message string) {
		httpkit.Close(w) // the client may still be sending
		httpkit.Text(w, status, message)
	}
	headers := httpkit.MetaHeaders(r)
	if message := httpkit.CheckMeta(headers); message != "" {
		refuse(http.StatusBadRequest, message)
		return
	}
	meta := map[string]string{}
	for _, m := range headers {
		meta[m.Key] = m.Value
	}

	taken := func(fileCount int) {
		httpkit.Text(w, http.StatusConflict, fmt.Sprintf("version %s of %s is already published (%d files); docs versions are immutable — publish a new version", version, name, fileCount))
	}
	// published answers when the version is there, or when that is not known.
	published := func() bool {
		existing, found, err := getSite(ctx, d.DB, repository, name, version)
		if err != nil {
			h.fail(w, r, "checking whether a version is published", err)
			return true
		}
		if found {
			taken(existing.FileCount)
		}
		return found
	}

	// Fill a temp directory on the volume. Nothing is visible until the
	// rename below.
	tree, err := d.Volume.StageTree()
	if err != nil {
		h.fail(w, r, "staging a bundle", err)
		return
	}
	defer tree.Discard()
	body := httpkit.Upload(w, r, d.Config.UploadIdleTimeout)
	var bundle []bundleFile
	if isList(r) {
		if bundle, err = readList(body, d.Config.Limits.Docs, meta); err == nil {
			if published() {
				return
			}
			err = linkBaselines(ctx, d, tree, bundle)
		}
	} else {
		bundle, err = unpack(ctx, tree, &source{r: body}, d.Config.Limits.Docs)
		if err == nil && len(bundle) == 0 {
			err = &refusal{http.StatusBadRequest, "the bundle for " + name + "@" + version + " carries no files — nothing to publish"}
		}
		if err == nil && published() {
			return
		}
	}
	var refused *refusal
	var lacking *lackingError
	switch {
	case err == nil:
	case errors.Is(err, errCeiling):
		httpkit.TooLargeBare(w)
		return
	case errors.As(err, &refused):
		refuse(refused.status, refused.message)
		return
	case errors.As(err, &lacking):
		writeJSON(w, http.StatusUnprocessableEntity, lacking.answer())
		return
	default:
		httpkit.Close(w)
		h.fail(w, r, "filling a bundle's directory", err)
		return
	}

	dir, err := Dir(repository, name, version)
	if err != nil {
		h.fail(w, r, "building the version's path", err)
		return
	}
	var total int64
	paths := make([]string, len(bundle))
	stored := make([]string, len(bundle))
	types := make([]string, len(bundle))
	sizes := make([]int64, len(bundle))
	sums := make([]string, len(bundle))
	for i, f := range bundle {
		paths[i], stored[i], types[i], sizes[i], sums[i] = f.Path, dir+"/"+f.Path, f.MediaType, f.Size, f.SHA256
		total += f.Size
	}
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		h.fail(w, r, "encoding the metadata", err)
		return
	}
	var publisher *string
	if claims := ingress.Publisher(ctx); claims != nil && claims.Subject != "" {
		publisher = &claims.Subject
	}

	// The rows and the rename in one transaction. The docs_site row is the
	// lock: a second publisher of this version waits here and then finds it.
	tx, err := d.DB.Begin(ctx)
	if err != nil {
		h.fail(w, r, "starting the publish", err)
		return
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	q := store.New(tx)
	now := stamp(d.Clock()) // the one clock of a publish
	row, err := q.DocsInsertSite(ctx, store.DocsInsertSiteParams{
		Repository: repository, Name: name, Version: version,
		FileCount: int32(len(bundle)), TotalBytes: total,
		PublishedAt: now, PublishedBy: publisher, Source: files.SourcePublish, Meta: metaJSON, StoredAt: now,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		_ = tx.Rollback(ctx)
		winner, _, err := getSite(ctx, d.DB, repository, name, version)
		if err != nil {
			h.fail(w, r, "reading the published version", err)
			return
		}
		taken(winner.FileCount)
		return
	}
	if err != nil {
		h.fail(w, r, "writing the version", err)
		return
	}
	if err := q.DocsInsertStoredFiles(ctx, store.DocsInsertStoredFilesParams{
		Paths: stored, Repository: repository, Sizes: sizes, Sha256s: sums, ContentTypes: types, PublishedBy: publisher,
	}); err != nil {
		h.fail(w, r, "writing the file rows", err)
		return
	}
	if err := q.DocsInsertFiles(ctx, store.DocsInsertFilesParams{
		Repository: repository, Name: name, Version: version, Paths: paths, MediaTypes: types, Sizes: sizes, Sha256s: sums,
	}); err != nil {
		h.fail(w, r, "writing the docs file rows", err)
		return
	}
	// This transaction owns the version, so it owns the directory: one
	// found there has no rows (a crash between the rename and the commit
	// left it).
	if err := d.Volume.DeleteTree(dir); err != nil {
		h.fail(w, r, "clearing the version's directory", err)
		return
	}
	if err := tree.Commit(dir); err != nil {
		h.fail(w, r, "moving the bundle into place", err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		// The directory is in place without rows: not served, and replaced
		// by the next publish of this version.
		h.fail(w, r, "committing the publish", err)
		return
	}
	writeJSON(w, http.StatusCreated, describe(versionOf(row)))
}

// stamp is a time as the database keeps it: UTC, whole microseconds.
func stamp(t time.Time) pgtype.Timestamptz {
	return pgtype.Timestamptz{Time: t.UTC().Truncate(time.Microsecond), Valid: true}
}
