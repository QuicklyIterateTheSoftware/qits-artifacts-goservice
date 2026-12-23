package gomod

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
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
	goDocTimeout       = 30 * time.Second
	goFileTimeout      = 10 * time.Minute
	maxGoDocumentBytes = 4 << 20
)

var (
	goQueryRE = regexp.MustCompile(`^[A-Za-z0-9._+~!-]{1,255}$`)
	sumdbTile = regexp.MustCompile(`^tile/[0-9]{1,2}/(?:data|[0-9]{1,2})/(?:x[0-9]{3}/)*[0-9]{3}(?:\.p/[0-9]{1,3})?$`)
)

func (h *handler) serveProxy(w http.ResponseWriter, r *http.Request, repository string, req request) {
	if req.kind == kindSumdb {
		h.serveSumdb(w, r, req.module, req.version)
		return
	}
	module, why := decodeModule(req.module)
	if why != "" {
		fail(w, http.StatusNotFound, "invalid module path "+req.module+": "+why)
		return
	}
	if prefix := h.modulePrefix(); prefix != "" && isUnder(module, prefix) {
		fail(w, http.StatusNotFound, "internal module "+module+" is not served by go-proxy")
		return
	}
	switch req.kind {
	case kindList, kindLatest:
		h.serveProxyDocument(w, r, repository, module, req)
	default:
		h.serveProxyFile(w, r, repository, module, req)
	}
}

func (h *handler) serveSumdb(w http.ResponseWriter, r *http.Request, name, rest string) {
	if name != h.d.Config.Mirror.GoSumdbName {
		fail(w, http.StatusNotFound, "unknown sumdb: "+name)
		return
	}
	if rest == "supported" {
		w.WriteHeader(http.StatusOK)
		return
	}
	if !isSumdbPath(rest) {
		fail(w, http.StatusNotFound, "invalid sumdb path: "+rest)
		return
	}
	target, err := underURL(h.d.Config.Mirror.GoSumdbUpstream, rest)
	if err != nil {
		fail(w, http.StatusNotFound, "invalid sumdb path: "+rest)
		return
	}
	reqCtx, cancel := context.WithTimeout(r.Context(), goDocTimeout)
	defer cancel()
	res, err := h.upstream.Do(reqCtx, http.MethodGet, target, nil)
	if err != nil {
		fail(w, http.StatusBadGateway, "upstream sumdb error")
		return
	}
	defer res.Body.Close()

	body, err := proxyhttp.ReadCapped(res.Body, maxGoDocumentBytes)
	if err != nil {
		fail(w, http.StatusBadGateway, "upstream sumdb response too large or failed")
		return
	}
	ct := res.Header.Get("Content-Type")
	if ct == "" {
		ct = textType
	}
	respond(w, res.StatusCode, ct, res.Header.Get("Cache-Control"), body)
}

// afterCacheMiss, when set (tests only), runs after a proxy request found the
// cache empty and before it takes h.mu to coalesce. kind is "doc" or "file",
// key the in-flight key.
var afterCacheMiss atomic.Pointer[func(kind, key string)]

func (h *handler) serveProxyDocument(w http.ResponseWriter, r *http.Request, repository, module string, req request) {
	ctx := r.Context()
	q := h.d.Queries()
	docName := req.kind // "list" or "latest"
	ct := textType
	if docName == kindLatest {
		ct = jsonType
	}
	cached, err := q.MirrorGetGoDocument(ctx, store.MirrorGetGoDocumentParams{
		Repository: repository,
		ModulePath: module,
		Name:       docName,
	})
	hasCached := true
	if errors.Is(err, pgx.ErrNoRows) {
		hasCached = false
	} else if err != nil {
		h.d.Fail(w, r, "go proxy document lookup", err)
		return
	}

	now := h.d.Clock()
	if hasCached && now.Sub(cached.FetchedAt.Time) <= h.d.Config.Mirror.GoDocumentTTL {
		respond(w, http.StatusOK, ct, noCache, []byte(cached.Doc))
		return
	}

	key := repository + ":" + module + ":" + docName
	if hook := afterCacheMiss.Load(); hook != nil {
		(*hook)("doc", key)
	}
	h.mu.Lock()
	if call, ok := h.inflightDoc[key]; ok {
		h.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-call.done:
		}
		if call.status != http.StatusOK {
			fail(w, call.status, call.msg)
			return
		}
		respond(w, http.StatusOK, call.ct, call.cc, call.body)
		return
	}
	call := &inflightResult{done: make(chan struct{})}
	h.inflightDoc[key] = call
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.inflightDoc, key)
		h.mu.Unlock()
		close(call.done)
	}()

	// The cache was read before taking the in-flight slot, so a leader that
	// finished in between has already stored and left. Leaders store before
	// their deferred cleanup, hence one re-read here is enough.
	if row, rerr := q.MirrorGetGoDocument(ctx, store.MirrorGetGoDocumentParams{
		Repository: repository,
		ModulePath: module,
		Name:       docName,
	}); rerr == nil {
		cached, hasCached = row, true
		if now.Sub(row.FetchedAt.Time) <= h.d.Config.Mirror.GoDocumentTTL {
			call.status, call.ct, call.cc, call.body = http.StatusOK, ct, noCache, []byte(row.Doc)
			respond(w, http.StatusOK, ct, noCache, call.body)
			return
		}
	}

	rel := req.module + "/@v/list"
	if docName == kindLatest {
		rel = req.module + "/@latest"
	}
	target, err := underURL(h.d.Config.Mirror.GoUpstream, rel)
	if err != nil {
		call.status, call.msg = http.StatusNotFound, "invalid module path "+req.module
		fail(w, call.status, call.msg)
		return
	}
	reqCtx, cancel := context.WithTimeout(context.Background(), goDocTimeout)
	defer cancel()
	hdr := make(http.Header)
	if hasCached {
		if cached.Etag != nil && *cached.Etag != "" {
			hdr.Set("If-None-Match", *cached.Etag)
		} else if cached.LastModified != nil && *cached.LastModified != "" {
			hdr.Set("If-Modified-Since", *cached.LastModified)
		}
	}
	res, fetchErr := h.upstream.Do(reqCtx, http.MethodGet, target, hdr)
	if fetchErr != nil {
		if hasCached {
			h.d.Log.Warn("go proxy: upstream document fetch failed; serving stale cache", "module", module, "kind", docName, "error", fetchErr)
			call.status, call.ct, call.cc, call.body = http.StatusOK, ct, noCache, []byte(cached.Doc)
			respond(w, http.StatusOK, ct, noCache, call.body)
			return
		}
		call.status, call.msg = http.StatusBadGateway, "upstream go proxy unreachable for "+module
		fail(w, call.status, call.msg)
		return
	}
	defer res.Body.Close()

	switch res.StatusCode {
	case http.StatusNotModified:
		if hasCached {
			_ = q.MirrorTouchGoDocument(reqCtx, store.MirrorTouchGoDocumentParams{
				Repository:   repository,
				ModulePath:   module,
				Name:         docName,
				FetchedAt:    pgtype.Timestamptz{Time: now.UTC(), Valid: true},
				Etag:         optText(res.Header.Get("ETag")),
				LastModified: optText(res.Header.Get("Last-Modified")),
			})
			call.status, call.ct, call.cc, call.body = http.StatusOK, ct, noCache, []byte(cached.Doc)
			respond(w, http.StatusOK, ct, noCache, call.body)
			return
		}
		call.status, call.msg = http.StatusBadGateway, "upstream go proxy returned 304 without cached document"
		fail(w, call.status, call.msg)
	case http.StatusOK:
		raw, readErr := proxyhttp.ReadCapped(res.Body, maxGoDocumentBytes)
		if readErr != nil || bytes.HasPrefix(bytes.TrimSpace(raw), []byte("<")) {
			if hasCached {
				h.d.Log.Warn("go proxy: upstream returned invalid document; serving stale cache", "module", module, "kind", docName)
				call.status, call.ct, call.cc, call.body = http.StatusOK, ct, noCache, []byte(cached.Doc)
				respond(w, http.StatusOK, ct, noCache, call.body)
				return
			}
			call.status, call.msg = http.StatusBadGateway, "upstream go proxy returned invalid document for "+module
			fail(w, call.status, call.msg)
			return
		}
		if err := q.MirrorUpsertGoDocument(reqCtx, store.MirrorUpsertGoDocumentParams{
			Repository:   repository,
			ModulePath:   module,
			Name:         docName,
			Doc:          string(raw),
			Etag:         optText(res.Header.Get("ETag")),
			LastModified: optText(res.Header.Get("Last-Modified")),
			FetchedAt:    pgtype.Timestamptz{Time: now.UTC(), Valid: true},
		}); err != nil {
			call.status, call.msg = http.StatusInternalServerError, "internal go proxy error"
			h.d.Fail(w, r, "storing go proxy document", err)
			return
		}
		call.status, call.ct, call.cc, call.body = http.StatusOK, ct, noCache, raw
		respond(w, http.StatusOK, ct, noCache, raw)
	case http.StatusNotFound, http.StatusGone:
		if hasCached {
			call.status, call.ct, call.cc, call.body = http.StatusOK, ct, noCache, []byte(cached.Doc)
			respond(w, http.StatusOK, ct, noCache, call.body)
			return
		}
		call.status, call.msg = res.StatusCode, "not found: "+module
		fail(w, res.StatusCode, call.msg)
	default:
		if hasCached {
			h.d.Log.Warn("go proxy: upstream document status; serving stale cache", "module", module, "kind", docName, "status", res.StatusCode)
			call.status, call.ct, call.cc, call.body = http.StatusOK, ct, noCache, []byte(cached.Doc)
			respond(w, http.StatusOK, ct, noCache, call.body)
			return
		}
		call.status, call.msg = http.StatusBadGateway, "upstream go proxy error for "+module
		fail(w, call.status, call.msg)
	}
}

func (h *handler) serveProxyFile(w http.ResponseWriter, r *http.Request, repository, module string, req request) {
	ctx := r.Context()
	version, ok := Unescape(req.version)
	if !ok {
		fail(w, http.StatusNotFound, "invalid version "+req.version)
		return
	}
	_, canonical := ParseVersion(version)
	if !canonical {
		if req.kind != KindInfo || !isValidGoQuery(req.version) {
			fail(w, http.StatusNotFound, "invalid version "+req.version+": not a canonical semantic version")
			return
		}
		h.serveGoQueryInfo(w, r, req)
		return
	}

	q := h.d.Queries()
	key := store.GomodFilesOfVersionParams{Repository: repository, ModulePath: module, Version: version}
	rows, err := q.GomodFilesOfVersion(ctx, key)
	if err != nil {
		h.d.Fail(w, r, "go proxy file lookup", err)
		return
	}
	if row, stored := kindsOf(rows)[req.kind]; stored {
		f, info, openErr := h.d.Volume.OpenFile(row.Path)
		if openErr == nil {
			defer f.Close()
			if err := h.d.Files.Touch(ctx, row.Path); err != nil {
				h.d.Fail(w, r, "go access time", err)
				return
			}
			w.Header().Set("Content-Type", contentTypeOf(req.kind))
			w.Header().Set("ETag", `"`+row.Sha256+`"`)
			w.Header().Set("Cache-Control", immutable)
			_ = httpkit.SendFile(w, r, http.StatusOK, f, info.Size, h.d.Config.DownloadStallTimeout)
			return
		}
		if !errors.Is(openErr, blobfs.ErrNotFound) {
			h.d.Fail(w, r, "go proxy open file", openErr)
			return
		}
		if !h.heal.Allow(repository + ":" + module + "@" + version + "." + req.kind) {
			fail(w, http.StatusNotFound, "the bytes of "+module+"@"+version+"."+req.kind+" are not stored")
			return
		}
		_, _ = q.DeleteStoredFile(ctx, row.Path)
	}

	// Cache miss: coalesce concurrent upstream fetches for the same module file.
	flightKey := repository + ":" + module + "@" + version + "." + req.kind
	if hook := afterCacheMiss.Load(); hook != nil {
		(*hook)("file", flightKey)
	}
	h.mu.Lock()
	if call, ok := h.inflightFile[flightKey]; ok {
		h.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-call.done:
		}
		if call.status != 0 {
			fail(w, call.status, call.msg)
			return
		}
		h.serveStoredProxyFile(w, r, repository, module, version, req.kind)
		return
	}
	call := &inflightResult{done: make(chan struct{})}
	h.inflightFile[flightKey] = call
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.inflightFile, flightKey)
		h.mu.Unlock()
		close(call.done)
	}()

	// Re-read the store: a leader that finished between our first lookup and
	// winning the slot has stored the file already (call.status stays 0, so
	// followers serve the stored file too).
	if again, aerr := q.GomodFilesOfVersion(ctx, key); aerr == nil {
		if _, stored := kindsOf(again)[req.kind]; stored {
			h.serveStoredProxyFile(w, r, repository, module, version, req.kind)
			return
		}
	}

	target, err := underURL(h.d.Config.Mirror.GoUpstream, req.module+"/@v/"+req.version+"."+req.kind)
	if err != nil {
		call.status, call.msg = http.StatusNotFound, "invalid module path "+req.module
		fail(w, call.status, call.msg)
		return
	}
	fetchCtx, cancel := context.WithTimeout(context.Background(), goFileTimeout)
	defer cancel()
	res, err := h.upstream.Do(fetchCtx, http.MethodGet, target, nil)
	if err != nil {
		call.status, call.msg = http.StatusBadGateway, "upstream go proxy unreachable for "+module+"@"+version
		fail(w, call.status, call.msg)
		return
	}
	defer res.Body.Close()

	switch res.StatusCode {
	case http.StatusNotFound, http.StatusGone:
		call.status, call.msg = res.StatusCode, "not found: "+module+"@"+version
		fail(w, call.status, call.msg)
		return
	case http.StatusOK:
	default:
		call.status, call.msg = http.StatusBadGateway, "upstream go proxy error for "+module+"@"+version
		fail(w, call.status, call.msg)
		return
	}

	limit := h.capOf(req.kind)
	if res.ContentLength > limit {
		call.status, call.msg = http.StatusRequestEntityTooLarge, httpkit.CapMessage(limit)
		fail(w, call.status, call.msg)
		return
	}
	temp, err := h.d.Volume.Stage(fetchCtx, res.Body, blobfs.WriteOptions{MaxBytes: limit})
	var tooLarge *blobfs.TooLargeError
	if errors.As(err, &tooLarge) {
		call.status, call.msg = http.StatusRequestEntityTooLarge, httpkit.CapMessage(tooLarge.Limit)
		fail(w, call.status, call.msg)
		return
	}
	if err != nil {
		call.status, call.msg = http.StatusBadGateway, "upstream go proxy stream failed for "+module+"@"+version
		fail(w, call.status, call.msg)
		return
	}
	defer temp.Discard()

	volPath, err := filePath(repository, req.module, req.version, req.kind)
	if err != nil {
		call.status, call.msg = http.StatusBadRequest, "invalid module path "+req.module
		fail(w, call.status, call.msg)
		return
	}
	if err := q.GomodEnsureVersion(fetchCtx, store.GomodEnsureVersionParams{Repository: repository, ModulePath: module, Version: version}); err != nil {
		call.status, call.msg = http.StatusInternalServerError, "internal go proxy error"
		h.d.Fail(w, r, "go proxy ensure version", err)
		return
	}
	nowTS := pgtype.Timestamptz{Time: h.d.Clock().UTC(), Valid: true}
	_, _, err = h.d.Files.Publish(fetchCtx, temp, files.New{
		Path:        volPath,
		Repository:  repository,
		ContentType: contentTypeOf(req.kind),
		Source:      files.SourceUpstream,
	}, func(q *store.Queries) error {
		if _, err := q.GomodLockVersion(fetchCtx, store.GomodLockVersionParams{Repository: repository, ModulePath: module, Version: version}); err != nil {
			return err
		}
		existing, err := q.GomodFilesOfVersion(fetchCtx, key)
		if err != nil {
			return err
		}
		if _, exists := kindsOf(existing)[req.kind]; exists {
			return nil
		}
		return q.GomodInsertFile(fetchCtx, store.GomodInsertFileParams{
			Repository: repository,
			ModulePath: module,
			Version:    version,
			Kind:       req.kind,
			Path:       volPath,
			CreatedAt:  nowTS,
		})
	})
	if err != nil {
		call.status, call.msg = http.StatusInternalServerError, "internal go proxy error"
		h.d.Fail(w, r, "go proxy store file", err)
		return
	}

	h.serveStoredProxyFile(w, r, repository, module, version, req.kind)
}

func (h *handler) serveStoredProxyFile(w http.ResponseWriter, r *http.Request, repository, module, version, kind string) {
	ctx := r.Context()
	rows, err := h.d.Queries().GomodFilesOfVersion(ctx, store.GomodFilesOfVersionParams{Repository: repository, ModulePath: module, Version: version})
	if err != nil {
		h.d.Fail(w, r, "go proxy open stored file", err)
		return
	}
	row, stored := kindsOf(rows)[kind]
	if !stored {
		fail(w, http.StatusNotFound, "not found: "+module+"@"+version)
		return
	}
	f, info, err := h.d.Volume.OpenFile(row.Path)
	if err != nil {
		h.d.Fail(w, r, "go proxy open stored file", err)
		return
	}
	defer f.Close()
	_ = h.d.Files.Touch(ctx, row.Path)
	w.Header().Set("Content-Type", contentTypeOf(kind))
	if row.Sha256 != "" {
		w.Header().Set("ETag", `"`+row.Sha256+`"`)
	}
	w.Header().Set("Cache-Control", immutable)
	_ = httpkit.SendFile(w, r, http.StatusOK, f, info.Size, h.d.Config.DownloadStallTimeout)
}

func (h *handler) serveGoQueryInfo(w http.ResponseWriter, r *http.Request, req request) {
	target, err := underURL(h.d.Config.Mirror.GoUpstream, req.module+"/@v/"+req.version+".info")
	if err != nil {
		fail(w, http.StatusNotFound, "invalid query "+req.version)
		return
	}
	reqCtx, cancel := context.WithTimeout(r.Context(), goDocTimeout)
	defer cancel()
	res, err := h.upstream.Do(reqCtx, http.MethodGet, target, nil)
	if err != nil {
		fail(w, http.StatusBadGateway, "upstream go proxy unreachable")
		return
	}
	defer res.Body.Close()

	switch res.StatusCode {
	case http.StatusNotFound, http.StatusGone:
		fail(w, res.StatusCode, "not found: "+req.module+"@"+req.version)
	case http.StatusOK:
		raw, err := proxyhttp.ReadCapped(res.Body, MaxInfoBytes)
		if err != nil {
			fail(w, http.StatusBadGateway, "upstream info response invalid")
			return
		}
		respond(w, http.StatusOK, jsonType, noCache, raw)
	default:
		fail(w, http.StatusBadGateway, "upstream go proxy error")
	}
}

func isValidGoQuery(escaped string) bool {
	if !goQueryRE.MatchString(escaped) || strings.Contains(escaped, "..") || strings.HasPrefix(escaped, ".") || strings.HasPrefix(escaped, "-") {
		return false
	}
	_, ok := Unescape(escaped)
	return ok
}

func isSumdbPath(rest string) bool {
	if rest == "latest" {
		return true
	}
	if target, ok := strings.CutPrefix(rest, "lookup/"); ok {
		at := strings.LastIndexByte(target, '@')
		if at <= 0 {
			return false
		}
		mod, okM := Unescape(target[:at])
		ver, okV := Unescape(target[at+1:])
		if !okM || !okV || CheckModulePath(mod) != "" {
			return false
		}
		_, canonical := ParseVersion(ver)
		return canonical
	}
	return sumdbTile.MatchString(rest)
}

func underURL(base, relPath string) (string, error) {
	trimmed := strings.TrimRight(base, "/")
	root, err := url.Parse(trimmed)
	if err != nil || root.Scheme == "" || root.Host == "" {
		return "", errors.New("invalid upstream base URL")
	}
	segments := strings.Split(relPath, "/")
	for i, seg := range segments {
		if seg == "" || seg == "." || seg == ".." {
			return "", errors.New("invalid path segment")
		}
		segments[i] = encodeSegment(seg)
	}
	joined := trimmed + "/" + strings.Join(segments, "/")
	parsed, err := url.Parse(joined)
	if err != nil {
		return "", err
	}
	if !strings.EqualFold(parsed.Scheme, root.Scheme) || !strings.EqualFold(parsed.Host, root.Host) || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", errors.New("escaped upstream base")
	}
	return joined, nil
}

func encodeSegment(seg string) string {
	var b strings.Builder
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		keep := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || strings.IndexByte("-._~!+@", c) >= 0
		if keep {
			b.WriteByte(c)
		} else {
			const hex = "0123456789ABCDEF"
			b.WriteByte('%')
			b.WriteByte(hex[c>>4])
			b.WriteByte(hex[c&0xf])
		}
	}
	return b.String()
}

func optText(v string) *string {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil
	}
	return &v
}
