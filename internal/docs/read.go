package docs

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
)

const cacheForever = "public, max-age=31536000, immutable"

// file is GET and HEAD of one file. The path is matched exactly: there is
// no index.html fallback and no directory listing.
func (h *handler) file(w http.ResponseWriter, r *http.Request, repository, name, version, path string) {
	d, ctx := h.d, r.Context()
	if !h.repository(w, r, repository) {
		return
	}
	absent := func() {
		httpkit.Text(w, http.StatusNotFound, "no such file in "+name+"@"+version+": "+path)
	}
	unstored := func() {
		httpkit.Text(w, http.StatusNotFound, "the bytes of "+path+" in "+name+"@"+version+" are not stored")
	}
	site, found, err := h.find(ctx, h.caller(r), repository, name, version) // upstream: copies the file list on a miss
	if err != nil {
		h.upstreamFailure(w, "reading a version", err)
		return
	}
	if !found {
		absent()
		return
	}
	row, err := d.Queries().DocsGetFile(ctx, store.DocsGetFileParams{Repository: repository, Name: name, Version: version, Path: path})
	if errors.Is(err, pgx.ErrNoRows) {
		absent()
		return
	}
	if err != nil {
		h.fail(w, "reading a file row", err)
		return
	}
	dir, err := Dir(repository, name, version)
	if err != nil {
		absent()
		return
	}
	target, err := blobfs.JoinPath(dir, path)
	if err != nil {
		unstored() // a path of the Java service that cannot be a file here
		return
	}
	f, stored, err := d.Files.Open(ctx, target)
	switch {
	case err == nil:
		defer f.Close()
		h.touch(ctx, repository, name, version)
		w.Header().Set("Content-Type", row.MediaType)
		w.Header().Set("ETag", `"`+stored.Sha256+`"`)
		w.Header().Set("Cache-Control", cacheForever)
		_ = httpkit.SendFile(w, r, http.StatusOK, f, stored.SizeBytes, d.Config.DownloadStallTimeout)
	case !errors.Is(err, files.ErrNotFound) && !errors.Is(err, blobfs.ErrNotFound):
		h.fail(w, "opening a file", err)
	case site.Source != files.SourceUpstream || !d.Upstream.Enabled():
		unstored()
	default:
		h.copyFile(w, r, repository, name, version, path, unstored)
	}
}

// copyFile serves a file of a copied version whose bytes are still only in
// the Java service, and keeps what it served. (upstream)
func (h *handler) copyFile(w http.ResponseWriter, r *http.Request, repository, name, version, path string, unstored func()) {
	d := h.d
	req := r
	h.touch(r.Context(), repository, name, version)
	// The copy must not stop when the client leaves after the last byte.
	ctx := context.WithoutCancel(r.Context())
	err := d.Upstream.Relay(w, req, r.URL.EscapedPath(), blobfs.WriteOptions{MaxBytes: d.Config.Limits.Docs}, nil,
		func(got *upstream.Fetched) error {
			return storeCopied(ctx, d, got.Temp, repository, name, version, path, got.Header.Get("Content-Type"))
		})
	switch {
	case err == nil, errors.Is(err, upstream.ErrServed):
	case errors.Is(err, upstream.ErrNotFound), errors.Is(err, upstream.ErrOff):
		unstored()
	default:
		h.upstreamFailure(w, "copying a file", err)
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
	ctx := r.Context()
	if !h.repository(w, r, repository) {
		return
	}
	site, found, err := h.find(ctx, h.caller(r), repository, name, version) // upstream: copies the file list on a miss
	if err != nil {
		h.upstreamFailure(w, "reading a version", err)
		return
	}
	if !found {
		httpkit.Text(w, http.StatusNotFound, "no such docs version: "+name+"@"+version)
		return
	}
	list, err := Files(ctx, h.d.DB, repository, name, version)
	if err != nil {
		h.fail(w, "listing files", err)
		return
	}
	paths := make([]string, len(list))
	for i, f := range list {
		paths[i] = f.Path
	}
	out := describe(site)
	out.Files = &paths
	writeJSON(w, http.StatusOK, out)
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
		h.fail(w, "listing versions", err)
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
	if h.d.Upstream.Enabled() { // upstream: the union with the Java service's versions
		path := r.URL.EscapedPath()
		if r.URL.RawQuery != "" {
			path += "?" + r.URL.RawQuery
		}
		java, javaKnown, err := h.javaVersions(upstream.Listing(ctx), h.caller(r), path, repository)
		if err != nil && known && upstream.Outage(err) {
			// The Java service failed: the versions held here alone.
			h.d.Log.Warn("docs: the Java service failed; the list names this store only", "name", name, "error", err)
			upstream.MarkLocalOnly(w)
			java, err = nil, nil
		}
		if err != nil {
			h.upstreamFailure(w, "listing versions", err)
			return
		}
		known = known || javaKnown
		kept = mergeVersions(kept, java)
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
		h.fail(w, "listing sites", err)
		return
	}
	var theirs []Site
	java := h.d.Upstream.Enabled()
	if java { // upstream: the union with the Java service's catalog
		theirs, err = h.javaCatalog(upstream.Listing(ctx), h.caller(r), r.URL.EscapedPath())
		if upstream.Outage(err) {
			// The Java service failed: every site held here, alone.
			h.d.Log.Warn("docs: the Java service failed; the catalog names this store only", "error", err)
			upstream.MarkLocalOnly(w)
			java, err = false, nil
		}
		if err != nil {
			h.upstreamFailure(w, "listing sites", err)
			return
		}
	}
	versions := make([]Version, 0, len(all))
	for _, row := range all {
		if java && row.Source == files.SourceUpstream {
			continue // upstream: counted by the Java service's catalog
		}
		versions = append(versions, versionOf(row))
	}
	catalog := Catalog(versions)
	if java {
		catalog = mergeCatalog(catalog, theirs)
	}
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
