package docs

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

const cacheForever = "public, max-age=31536000, immutable"

// errAbsent: the version or the path is not published. errUnstored: it is,
// and its bytes never arrived (a version copied from the retired Java
// service).
var (
	errAbsent   = errors.New("docs: no such file")
	errUnstored = errors.New("docs: the bytes are not stored")
)

// opened is one file of a version, ready to send.
type opened struct {
	*os.File
	mediaType, sha256 string
	size              int64
}

// open finds one file. The path is matched exactly: there is no index.html
// fallback and no directory listing. The caller sends or closes the file.
func (h *handler) open(ctx context.Context, repository, name, version, path string) (*opened, error) {
	d := h.d
	_, found, err := getSite(ctx, d.DB, repository, name, version)
	if err != nil {
		return nil, fmt.Errorf("the version: %w", err)
	}
	if !found {
		return nil, errAbsent
	}
	row, err := d.Queries().DocsGetFile(ctx, store.DocsGetFileParams{Repository: repository, Name: name, Version: version, Path: path})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errAbsent
	}
	if err != nil {
		return nil, fmt.Errorf("the file row: %w", err)
	}
	dir, err := Dir(repository, name, version)
	if err != nil {
		return nil, errAbsent
	}
	target, err := blobfs.JoinPath(dir, path)
	if err != nil {
		return nil, errUnstored // a path copied from the Java service that cannot be a file here
	}
	f, stored, err := d.Files.Open(ctx, target)
	if errors.Is(err, files.ErrNotFound) || errors.Is(err, blobfs.ErrNotFound) {
		return nil, errUnstored
	}
	if err != nil {
		return nil, fmt.Errorf("the bytes: %w", err)
	}
	h.touch(ctx, repository, name, version)
	return &opened{f, row.MediaType, stored.Sha256, stored.SizeBytes}, nil
}

// send answers with the file and closes it.
func (h *handler) send(w http.ResponseWriter, r *http.Request, f *opened, cache string) {
	defer f.Close()
	w.Header().Set("Content-Type", f.mediaType)
	w.Header().Set("ETag", `"`+f.sha256+`"`)
	w.Header().Set("Cache-Control", cache)
	_ = httpkit.SendFile(w, r, http.StatusOK, f.File, f.size, h.d.Config.DownloadStallTimeout)
}

// file is GET and HEAD of one file.
func (h *handler) file(w http.ResponseWriter, r *http.Request, repository, name, version, path string) {
	if !h.repository(w, r, repository) {
		return
	}
	f, err := h.open(r.Context(), repository, name, version, path)
	switch {
	case errors.Is(err, errAbsent):
		httpkit.Text(w, http.StatusNotFound, "no such file in "+name+"@"+version+": "+path)
	case errors.Is(err, errUnstored):
		httpkit.Text(w, http.StatusNotFound, "the bytes of "+path+" in "+name+"@"+version+" are not stored")
	case err != nil:
		h.fail(w, r, "reading a file", err)
	default:
		h.send(w, r, f, cacheForever)
	}
}

// touch moves the version's accessed_at, at most once an hour. The GC reads
// it. A failure is logged and does not fail the read.
func (h *handler) touch(ctx context.Context, repository, name, version string) {
	now := h.d.Clock().UTC().Truncate(time.Microsecond)
	err := h.d.Queries().DocsTouchSite(context.WithoutCancel(ctx), store.DocsTouchSiteParams{
		Repository: repository, Name: name, Version: version, Now: pgtype.Timestamptz{Time: now, Valid: true},
	})
	if err != nil {
		h.d.Log.Warn("docs: moving accessed_at failed", "error", err)
	}
}

// version is GET of the version document: the description and every path.
func (h *handler) version(w http.ResponseWriter, r *http.Request, repository, name, version string) {
	if !h.repository(w, r, repository) {
		return
	}
	out, found, err := h.detail(r.Context(), repository, name, version)
	switch {
	case err != nil:
		h.fail(w, r, "reading a version", err)
	case !found:
		httpkit.Text(w, http.StatusNotFound, "no such docs version: "+name+"@"+version)
	default:
		writeJSON(w, http.StatusOK, out)
	}
}

// detail reads one version and its file list.
func (h *handler) detail(ctx context.Context, repository, name, version string) (description, bool, error) {
	site, found, err := getSite(ctx, h.d.DB, repository, name, version)
	if err != nil || !found {
		return description{}, false, err
	}
	if err := followRenames(ctx, h.d.DB, name, []Version{site}); err != nil {
		return description{}, false, err
	}
	list, err := Files(ctx, h.d.DB, repository, name, version)
	if err != nil {
		return description{}, false, err
	}
	paths := make([]string, len(list))
	for i, f := range list {
		paths[i] = f.Path
	}
	out := describe(site)
	out.Files = &paths
	return out, true, nil
}

// versions is GET of a site: its versions, newest first, filtered by the
// meta. predicates. An unknown site is 404 with or without a filter; a
// known site whose versions all fail the filter is 200 with an empty list.
func (h *handler) versions(w http.ResponseWriter, r *http.Request, repository, name string) {
	ctx := r.Context()
	if !h.repository(w, r, repository) {
		return
	}
	local, err := SiteVersions(ctx, h.d.DB, repository, name)
	if err != nil {
		h.fail(w, r, "listing versions", err)
		return
	}
	known := len(local) > 0
	want := predicates(r)
	kept := local[:0:0]
	for _, v := range local {
		if matches(v.Meta, want) {
			kept = append(kept, v)
		}
	}
	if !known {
		httpkit.Text(w, http.StatusNotFound, "no such docs site: "+name)
		return
	}
	listed := make([]description, 0, len(kept))
	for _, v := range kept {
		listed = append(listed, describe(v))
	}
	writeJSON(w, http.StatusOK, struct {
		Name     string        `json:"name"`
		Versions []description `json:"versions"`
	}{name, listed})
}

// sites is GET of the catalog: one line per site, by name.
func (h *handler) sites(w http.ResponseWriter, r *http.Request, repository string) {
	ctx := r.Context()
	if !h.repository(w, r, repository) {
		return
	}
	all, err := store.New(h.d.DB).DocsListAllVersions(ctx, repository)
	if err != nil {
		h.fail(w, r, "listing sites", err)
		return
	}
	versions := make([]Version, 0, len(all))
	for _, row := range all {
		versions = append(versions, versionOf(row))
	}
	if err := followRenames(ctx, h.d.DB, "", versions); err != nil {
		h.fail(w, r, "listing sites", err)
		return
	}
	catalog := Catalog(versions)
	type line struct {
		Name              string  `json:"name"`
		VersionCount      int     `json:"versionCount"`
		LatestVersion     string  `json:"latestVersion"`
		LatestPublishedAt string  `json:"latestPublishedAt"`
		LatestRepository  *string `json:"latestRepository,omitempty"`
	}
	listed := make([]line, 0, len(catalog))
	for _, s := range catalog {
		listed = append(listed, line{s.Name, s.VersionCount, s.LatestVersion, httpkit.Instant(s.LatestPublishedAt), s.LatestRepository})
	}
	writeJSON(w, http.StatusOK, struct {
		Sites []line `json:"sites"`
	}{listed})
}
