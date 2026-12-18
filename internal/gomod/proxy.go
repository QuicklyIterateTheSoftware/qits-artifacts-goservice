package gomod

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"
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
		h.d.Fail(w, "go proxy document lookup", err)
		return
	}

	now := h.d.Clock()
	if hasCached && now.Sub(cached.FetchedAt.Time) <= h.d.Config.Mirror.GoDocumentTTL {
		respond(w, http.StatusOK, ct, noCache, []byte(cached.Doc))
		return
	}

	rel := req.module + "/@v/list"
	if docName == kindLatest {
		rel = req.module + "/@latest"
	}
	target, err := underURL(h.d.Config.Mirror.GoUpstream, rel)
	if err != nil {
		fail(w, http.StatusNotFound, "invalid module path "+req.module)
		return
	}
	reqCtx, cancel := context.WithTimeout(ctx, goDocTimeout)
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
			respond(w, http.StatusOK, ct, noCache, []byte(cached.Doc))
			return
		}
		fail(w, http.StatusBadGateway, "upstream go proxy unreachable for "+module)
		return
	}
	defer res.Body.Close()

	switch res.StatusCode {
	case http.StatusNotModified:
		if hasCached {
			_ = q.MirrorTouchGoDocument(ctx, store.MirrorTouchGoDocumentParams{
				Repository:   repository,
				ModulePath:   module,
				Name:         docName,
				FetchedAt:    pgtype.Timestamptz{Time: now.UTC(), Valid: true},
				Etag:         optText(res.Header.Get("ETag")),
				LastModified: optText(res.Header.Get("Last-Modified")),
			})
			respond(w, http.StatusOK, ct, noCache, []byte(cached.Doc))
			return
		}
		fail(w, http.StatusBadGateway, "upstream go proxy returned 304 without cached document")
	case http.StatusOK:
		raw, readErr := proxyhttp.ReadCapped(res.Body, maxGoDocumentBytes)
		if readErr != nil || bytes.HasPrefix(bytes.TrimSpace(raw), []byte("<")) {
			if hasCached {
				h.d.Log.Warn("go proxy: upstream returned invalid document; serving stale cache", "module", module, "kind", docName)
				respond(w, http.StatusOK, ct, noCache, []byte(cached.Doc))
				return
			}
			fail(w, http.StatusBadGateway, "upstream go proxy returned invalid document for "+module)
			return
		}
		if err := q.MirrorUpsertGoDocument(ctx, store.MirrorUpsertGoDocumentParams{
			Repository:   repository,
			ModulePath:   module,
			Name:         docName,
			Doc:          string(raw),
			Etag:         optText(res.Header.Get("ETag")),
			LastModified: optText(res.Header.Get("Last-Modified")),
			FetchedAt:    pgtype.Timestamptz{Time: now.UTC(), Valid: true},
		}); err != nil {
			h.d.Fail(w, "storing go proxy document", err)
			return
		}
		respond(w, http.StatusOK, ct, noCache, raw)
	case http.StatusNotFound, http.StatusGone:
		if hasCached {
			respond(w, http.StatusOK, ct, noCache, []byte(cached.Doc))
			return
		}
		fail(w, res.StatusCode, "not found: "+module)
	default:
		if hasCached {
			h.d.Log.Warn("go proxy: upstream document status; serving stale cache", "module", module, "kind", docName, "status", res.StatusCode)
			respond(w, http.StatusOK, ct, noCache, []byte(cached.Doc))
			return
		}
		fail(w, http.StatusBadGateway, "upstream go proxy error for "+module)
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
		h.d.Fail(w, "go proxy file lookup", err)
		return
	}
	if row, stored := kindsOf(rows)[req.kind]; stored {
		f, info, openErr := h.d.Volume.OpenFile(row.Path)
		if openErr == nil {
			defer f.Close()
			if err := h.d.Files.Touch(ctx, row.Path); err != nil {
				h.d.Fail(w, "go access time", err)
				return
			}
			w.Header().Set("Content-Type", contentTypeOf(req.kind))
			w.Header().Set("ETag", `"`+row.Sha256+`"`)
			w.Header().Set("Cache-Control", immutable)
			_ = httpkit.SendFile(w, r, http.StatusOK, f, info.Size, h.d.Config.DownloadStallTimeout)
			return
		}
		if !errors.Is(openErr, blobfs.ErrNotFound) {
			h.d.Fail(w, "go proxy open file", openErr)
			return
		}
		if !h.heal.Allow(repository + ":" + module + "@" + version + "." + req.kind) {
			fail(w, http.StatusNotFound, "the bytes of "+module+"@"+version+"."+req.kind+" are not stored")
			return
		}
		_, _ = q.DeleteStoredFile(ctx, row.Path)
	}

	target, err := underURL(h.d.Config.Mirror.GoUpstream, req.module+"/@v/"+req.version+"."+req.kind)
	if err != nil {
		fail(w, http.StatusNotFound, "invalid module path "+req.module)
		return
	}
	reqCtx, cancel := context.WithTimeout(ctx, goFileTimeout)
	defer cancel()
	res, err := h.upstream.Do(reqCtx, http.MethodGet, target, nil)
	if err != nil {
		fail(w, http.StatusBadGateway, "upstream go proxy unreachable for "+module+"@"+version)
		return
	}
	defer res.Body.Close()

	switch res.StatusCode {
	case http.StatusNotFound, http.StatusGone:
		fail(w, res.StatusCode, "not found: "+module+"@"+version)
		return
	case http.StatusOK:
	default:
		fail(w, http.StatusBadGateway, "upstream go proxy error for "+module+"@"+version)
		return
	}

	limit := h.capOf(req.kind)
	if res.ContentLength > limit {
		fail(w, http.StatusRequestEntityTooLarge, httpkit.CapMessage(limit))
		return
	}
	temp, err := h.d.Volume.Stage(ctx, res.Body, blobfs.WriteOptions{MaxBytes: limit})
	var tooLarge *blobfs.TooLargeError
	if errors.As(err, &tooLarge) {
		fail(w, http.StatusRequestEntityTooLarge, httpkit.CapMessage(tooLarge.Limit))
		return
	}
	if err != nil {
		fail(w, http.StatusBadGateway, "upstream go proxy stream failed for "+module+"@"+version)
		return
	}
	defer temp.Discard()

	volPath, err := filePath(repository, req.module, req.version, req.kind)
	if err != nil {
		fail(w, http.StatusBadRequest, "invalid module path "+req.module)
		return
	}
	if err := q.GomodEnsureVersion(ctx, store.GomodEnsureVersionParams{Repository: repository, ModulePath: module, Version: version}); err != nil {
		h.d.Fail(w, "go proxy ensure version", err)
		return
	}
	nowTS := pgtype.Timestamptz{Time: h.d.Clock().UTC(), Valid: true}
	_, _, err = h.d.Files.Publish(ctx, temp, files.New{
		Path:        volPath,
		Repository:  repository,
		ContentType: contentTypeOf(req.kind),
		Source:      files.SourceUpstream,
	}, func(q *store.Queries) error {
		if _, err := q.GomodLockVersion(ctx, store.GomodLockVersionParams{Repository: repository, ModulePath: module, Version: version}); err != nil {
			return err
		}
		return q.GomodInsertFile(ctx, store.GomodInsertFileParams{
			Repository: repository,
			ModulePath: module,
			Version:    version,
			Kind:       req.kind,
			Path:       volPath,
			CreatedAt:  nowTS,
		})
	})
	if err != nil {
		h.d.Fail(w, "go proxy store file", err)
		return
	}

	f, info, err := h.d.Volume.OpenFile(volPath)
	if err != nil {
		h.d.Fail(w, "go proxy open stored file", err)
		return
	}
	defer f.Close()
	_ = h.d.Files.Touch(ctx, volPath)
	row, _ := h.d.Files.Get(ctx, volPath)
	w.Header().Set("Content-Type", contentTypeOf(req.kind))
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
