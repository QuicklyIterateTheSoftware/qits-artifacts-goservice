package maven

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/proxyhttp"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

const (
	mavenMetadataTimeout = 30 * time.Second
	mavenFetchTimeout    = 10 * time.Minute
	maxMetadataBytes     = 16 << 20
)

func (h *handler) serveProxy(w http.ResponseWriter, r *http.Request, repository, path string) {
	file := fileOf(path)
	if isMetadata(file) {
		h.serveProxyMetadata(w, r, repository, path, "")
		return
	}
	if algorithm := metadataChecksumAlgorithm(file); algorithm != "" {
		docPath := MetadataFile
		if dir := directoryOf(path); dir != "" {
			docPath = dir + "/" + MetadataFile
		}
		h.serveProxyMetadata(w, r, repository, docPath, algorithm)
		return
	}
	h.serveProxyFile(w, r, repository, path)
}

// afterCacheMiss, when set (tests only), runs after a proxy request found the
// cache empty and before it takes h.mu to coalesce. kind is "meta" or "file",
// key the in-flight key.
var afterCacheMiss atomic.Pointer[func(kind, key string)]

func (h *handler) serveProxyMetadata(w http.ResponseWriter, r *http.Request, repository, docPath, algorithm string) {
	ctx := r.Context()
	q := h.d.Queries()
	cached, err := q.MirrorGetMavenMetadata(ctx, store.MirrorGetMavenMetadataParams{Repository: repository, Path: docPath})
	hasCached := true
	if errors.Is(err, pgx.ErrNoRows) {
		hasCached = false
	} else if err != nil {
		h.fail(w, r, "metadata lookup of "+docPath, err)
		return
	}

	now := h.d.Clock()
	ttl := h.d.Config.Mirror.MavenMetadataTTL
	if hasCached && now.Sub(cached.FetchedAt.Time) <= ttl {
		h.writeMetadataResponse(w, []byte(cached.Doc), algorithm)
		return
	}

	flightKey := repository + ":" + docPath
	if hook := afterCacheMiss.Load(); hook != nil {
		(*hook)("meta", flightKey)
	}
	h.mu.Lock()
	if call, ok := h.inflightMeta[flightKey]; ok {
		h.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-call.done:
		}
		if call.status != http.StatusOK {
			httpkit.Text(w, call.status, call.msg)
			return
		}
		h.writeMetadataResponse(w, call.doc, algorithm)
		return
	}
	call := &inflightMetadata{done: make(chan struct{})}
	h.inflightMeta[flightKey] = call
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.inflightMeta, flightKey)
		h.mu.Unlock()
		close(call.done)
	}()

	// The cache was read before taking the in-flight slot, so a leader that
	// finished in between has already stored and left. Leaders store before
	// their deferred cleanup, hence one re-read here is enough.
	if row, rerr := q.MirrorGetMavenMetadata(ctx, store.MirrorGetMavenMetadataParams{
		Repository: repository,
		Path:       docPath,
	}); rerr == nil {
		cached, hasCached = row, true
		now = h.d.Clock()
		if now.Sub(row.FetchedAt.Time) <= ttl {
			call.status, call.doc = http.StatusOK, []byte(row.Doc)
			h.writeMetadataResponse(w, call.doc, algorithm)
			return
		}
	}

	reqCtx, cancel := context.WithTimeout(context.Background(), mavenMetadataTimeout)
	defer cancel()
	hdr := make(http.Header)
	if hasCached {
		if cached.Etag != nil && *cached.Etag != "" {
			hdr.Set("If-None-Match", *cached.Etag)
		} else if cached.LastModified != nil && *cached.LastModified != "" {
			hdr.Set("If-Modified-Since", *cached.LastModified)
		}
	}
	res, fetchErr := h.fetchUpstream(reqCtx, repository, docPath, hdr)
	if fetchErr != nil {
		if hasCached {
			h.d.Log.Warn("maven proxy: upstream metadata fetch failed; serving stale cache", "repo", repository, "path", docPath, "error", fetchErr)
			call.status, call.doc = http.StatusOK, []byte(cached.Doc)
			h.writeMetadataResponse(w, call.doc, algorithm)
			return
		}
		call.status, call.msg = http.StatusBadGateway, "upstream maven metadata error for "+docPath
		httpkit.Text(w, call.status, call.msg)
		return
	}
	defer res.Body.Close()

	switch res.StatusCode {
	case http.StatusNotModified:
		if hasCached {
			_ = q.MirrorTouchMavenMetadata(reqCtx, store.MirrorTouchMavenMetadataParams{
				Repository:   repository,
				Path:         docPath,
				FetchedAt:    pgtype.Timestamptz{Time: now.UTC(), Valid: true},
				Etag:         optText(res.Header.Get("ETag")),
				LastModified: optText(res.Header.Get("Last-Modified")),
			})
			call.status, call.doc = http.StatusOK, []byte(cached.Doc)
			h.writeMetadataResponse(w, call.doc, algorithm)
			return
		}
		call.status, call.msg = http.StatusBadGateway, "upstream maven metadata returned 304 without cached copy"
		httpkit.Text(w, call.status, call.msg)
		return
	case http.StatusOK:
		raw, readErr := proxyhttp.ReadCapped(res.Body, maxMetadataBytes)
		if readErr != nil || !looksLikeMavenMetadata(raw) {
			if hasCached {
				h.d.Log.Warn("maven proxy: upstream returned invalid metadata; serving stale cache", "repo", repository, "path", docPath)
				call.status, call.doc = http.StatusOK, []byte(cached.Doc)
				h.writeMetadataResponse(w, call.doc, algorithm)
				return
			}
			call.status, call.msg = http.StatusBadGateway, "upstream maven metadata is invalid for "+docPath
			httpkit.Text(w, call.status, call.msg)
			return
		}
		if err := q.MirrorUpsertMavenMetadata(reqCtx, store.MirrorUpsertMavenMetadataParams{
			Repository:   repository,
			Path:         docPath,
			Doc:          string(raw),
			Etag:         optText(res.Header.Get("ETag")),
			LastModified: optText(res.Header.Get("Last-Modified")),
			FetchedAt:    pgtype.Timestamptz{Time: now.UTC(), Valid: true},
		}); err != nil {
			call.status = http.StatusInternalServerError
			call.msg = "internal maven repository error: the storing proxy metadata of " + docPath + " failed; the cause is in the service log"
			h.fail(w, r, "storing proxy metadata of "+docPath, err)
			return
		}
		call.status, call.doc = http.StatusOK, raw
		h.writeMetadataResponse(w, raw, algorithm)
	case http.StatusNotFound:
		if hasCached {
			call.status, call.doc = http.StatusOK, []byte(cached.Doc)
			h.writeMetadataResponse(w, call.doc, algorithm)
			return
		}
		call.status, call.msg = http.StatusNotFound, "no such artifact: "+docPath
		httpkit.Text(w, call.status, call.msg)
	default:
		if hasCached {
			h.d.Log.Warn("maven proxy: upstream metadata status; serving stale cache", "repo", repository, "path", docPath, "status", res.StatusCode)
			call.status, call.doc = http.StatusOK, []byte(cached.Doc)
			h.writeMetadataResponse(w, call.doc, algorithm)
			return
		}
		call.status, call.msg = http.StatusBadGateway, "upstream maven metadata error for "+docPath
		httpkit.Text(w, call.status, call.msg)
	}
}

func looksLikeMavenMetadata(raw []byte) bool {
	trimmed := strings.TrimSpace(string(raw))
	return strings.HasPrefix(trimmed, "<") && strings.Contains(trimmed, "<metadata")
}

func (h *handler) writeMetadataResponse(w http.ResponseWriter, doc []byte, algorithm string) {
	if algorithm != "" {
		httpkit.Text(w, http.StatusOK, hexDigest(newHash(algorithm), doc))
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Content-Length", itoa(len(doc)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(doc)
}

func (h *handler) serveProxyFile(w http.ResponseWriter, r *http.Request, repository, path string) {
	ctx := r.Context()
	d := h.d
	volumePath, err := VolumePath(repository, path)
	if err != nil {
		httpkit.Text(w, http.StatusNotFound, "no such artifact: "+path)
		return
	}

	// Fast path: already cached on disk.
	if f, row, err := d.Files.Open(ctx, volumePath); err == nil {
		defer f.Close()
		if err := d.Files.Touch(ctx, volumePath); err != nil {
			h.fail(w, r, "access tracking of "+path, err)
			return
		}
		h.sendCachedArtifact(w, r, path, f, row)
		return
	} else if errors.Is(err, blobfs.ErrNotFound) {
		if !h.heal.Allow(repository + ":" + path) {
			httpkit.Text(w, http.StatusNotFound, "the bytes of "+path+" are not stored")
			return
		}
		// Self-heal: drop orphaned row so pull-through can re-fetch from upstream.
		if _, delErr := d.Queries().DeleteStoredFile(ctx, volumePath); delErr != nil {
			h.fail(w, r, "self-heal drop of "+path, delErr)
			return
		}
	} else if !errors.Is(err, files.ErrNotFound) {
		h.fail(w, r, "read of "+path, err)
		return
	}

	// If the referenced artifact is already cached locally, serve its checksum
	// directly from stored hashes without hitting upstream a second time.
	if digest, ok := h.cachedChecksumFallback(ctx, repository, path); ok {
		httpkit.Text(w, http.StatusOK, digest)
		return
	}

	// Cache miss: coalesce concurrent upstream fetches for the same artifact.
	if hook := afterCacheMiss.Load(); hook != nil {
		(*hook)("file", volumePath)
	}
	h.mu.Lock()
	if call, ok := h.inflight[volumePath]; ok {
		h.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-call.done:
		}
		if call.status != 0 {
			httpkit.Text(w, call.status, call.msg)
			return
		}
		h.serveFromVolume(w, r, repository, path, volumePath)
		return
	}
	call := &inflightFetch{done: make(chan struct{})}
	h.inflight[volumePath] = call
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.inflight, volumePath)
		h.mu.Unlock()
		close(call.done)
	}()

	// Re-read the store: a leader that finished between our first lookup and
	// winning the slot has stored the file already (call.status stays 0, so
	// followers serve the stored file too).
	if f, row, oerr := d.Files.Open(ctx, volumePath); oerr == nil {
		defer f.Close()
		if err := d.Files.Touch(ctx, volumePath); err != nil {
			h.fail(w, r, "access tracking of "+path, err)
			return
		}
		h.sendCachedArtifact(w, r, path, f, row)
		return
	}
	if digest, ok := h.cachedChecksumFallback(ctx, repository, path); ok {
		call.status, call.msg = http.StatusOK, digest
		httpkit.Text(w, http.StatusOK, digest)
		return
	}

	fetchCtx, cancel := context.WithTimeout(context.Background(), mavenFetchTimeout)
	defer cancel()
	res, err := h.fetchUpstream(fetchCtx, repository, path, nil)
	if err != nil {
		if digest, ok := h.cachedChecksumFallback(fetchCtx, repository, path); ok {
			call.status, call.msg = http.StatusOK, digest
			httpkit.Text(w, http.StatusOK, digest)
			return
		}
		call.status, call.msg = http.StatusBadGateway, "upstream maven error for "+path
		httpkit.Text(w, call.status, call.msg)
		return
	}
	defer res.Body.Close()

	switch res.StatusCode {
	case http.StatusNotFound:
		call.status, call.msg = http.StatusNotFound, "no such artifact: "+path
		httpkit.Text(w, call.status, call.msg)
		return
	case http.StatusOK:
	default:
		if digest, ok := h.cachedChecksumFallback(fetchCtx, repository, path); ok {
			call.status, call.msg = http.StatusOK, digest
			httpkit.Text(w, http.StatusOK, digest)
			return
		}
		call.status, call.msg = http.StatusBadGateway, "upstream maven error for "+path
		httpkit.Text(w, call.status, call.msg)
		return
	}

	limit := d.Config.Limits.Maven
	if res.ContentLength > limit {
		call.status, call.msg = http.StatusRequestEntityTooLarge, httpkit.CapMessage(limit)
		httpkit.Text(w, call.status, call.msg)
		return
	}
	temp, err := d.Volume.Stage(fetchCtx, res.Body, blobfs.WriteOptions{MaxBytes: limit, Hashes: checksumHashes})
	var tooLarge *blobfs.TooLargeError
	if errors.As(err, &tooLarge) {
		call.status, call.msg = http.StatusRequestEntityTooLarge, httpkit.CapMessage(tooLarge.Limit)
		httpkit.Text(w, call.status, call.msg)
		return
	}
	if err != nil {
		call.status, call.msg = http.StatusBadGateway, "upstream maven download failed for "+path
		httpkit.Text(w, call.status, call.msg)
		return
	}
	defer temp.Discard()

	_, _, err = d.Files.Publish(fetchCtx, temp, files.New{
		Path:       volumePath,
		Repository: repository,
		Source:     files.SourceUpstream,
	}, func(q *store.Queries) error {
		return upsertFile(fetchCtx, q, repository, path, volumePath)
	})
	if err != nil {
		call.status, call.msg = http.StatusInternalServerError, "caching "+path+" failed"
		h.fail(w, r, "caching "+path, err)
		return
	}

	h.serveFromVolume(w, r, repository, path, volumePath)
}

func (h *handler) serveFromVolume(w http.ResponseWriter, r *http.Request, repository, path, volumePath string) {
	ctx := r.Context()
	f, row, err := h.d.Files.Open(ctx, volumePath)
	if err != nil {
		h.fail(w, r, "opening cached "+path, err)
		return
	}
	defer f.Close()
	if err := h.d.Files.Touch(ctx, volumePath); err != nil {
		h.fail(w, r, "access tracking of "+path, err)
		return
	}
	h.sendCachedArtifact(w, r, path, f, row)
}

func (h *handler) sendCachedArtifact(w http.ResponseWriter, r *http.Request, path string, f *os.File, row store.StoredFile) {
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("ETag", `"`+row.Sha256+`"`)
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	if err := httpkit.SendFile(w, r, http.StatusOK, f, row.SizeBytes, h.d.Config.DownloadStallTimeout); err != nil {
		h.d.Log.Debug("maven: a download ended early", "path", path, "error", err)
	}
}

func (h *handler) fetchUpstream(ctx context.Context, repository, relPath string, hdr http.Header) (*http.Response, error) {
	upstreams := h.d.Config.Mirror.MavenUpstreamsFor(repository)
	if len(upstreams) == 0 {
		return nil, fmt.Errorf("no maven upstream configured for %s", repository)
	}
	trimmed := strings.TrimLeft(relPath, "/")
	var lastErr error
	for i, base := range upstreams {
		targetURL := base + "/" + trimmed
		res, err := h.upstream.Do(ctx, http.MethodGet, targetURL, hdr)
		if err != nil {
			h.d.Log.Warn("maven proxy: upstream fetch error", "repo", repository, "path", relPath, "upstream", base, "error", err)
			lastErr = err
			continue
		}
		switch res.StatusCode {
		case http.StatusOK, http.StatusNotModified, http.StatusNotFound:
			return res, nil
		}
		h.d.Log.Warn("maven proxy: upstream status",
			"repo", repository, "path", relPath, "upstream", base,
			"status", res.StatusCode, "retry_after", res.Header.Get("Retry-After"))
		retryable := res.StatusCode == http.StatusForbidden || res.StatusCode == http.StatusTooManyRequests || res.StatusCode >= 500
		if !retryable || i == len(upstreams)-1 {
			return res, nil
		}
		res.Body.Close()
	}
	return nil, lastErr
}

func (h *handler) cachedChecksumFallback(ctx context.Context, repository, path string) (string, bool) {
	algorithm := checksumAlgorithm(fileOf(path))
	if algorithm == "" {
		return "", false
	}
	referenced := strings.TrimSuffix(path, "."+algorithm)
	req := (&http.Request{}).WithContext(ctx)
	digest, refusal, err := h.checksumOf(req, repository, referenced, algorithm)
	if err != nil || refusal != nil || digest == "" {
		return "", false
	}
	return digest, true
}

func optText(v string) *string {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil
	}
	return &v
}
