package npm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/proxyhttp"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

const (
	npmPackumentTimeout = 30 * time.Second
	npmTarballTimeout   = 10 * time.Minute
	maxPackumentBytes   = 64 << 20
)

func (h *registry) ensureProxyPackument(ctx context.Context, repository string, pkg packageName) (string, error) {
	q := h.d.Queries()
	cached, err := q.MirrorGetNpmPackument(ctx, store.MirrorGetNpmPackumentParams{
		Repository:  repository,
		PackageName: pkg.full,
	})
	hasCached := true
	if errors.Is(err, pgx.ErrNoRows) {
		hasCached = false
	} else if err != nil {
		return "", err
	}

	now := h.d.Clock()
	ttl := h.d.Config.Mirror.NPMPackumentTTL
	if hasCached && now.Sub(cached.FetchedAt.Time) <= ttl {
		return cached.Doc, nil
	}

	if h.packumentSem != nil {
		select {
		case h.packumentSem <- struct{}{}:
			defer func() { <-h.packumentSem }()
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}

	upstreamURL := strings.TrimRight(h.d.Config.Mirror.NPMUpstream, "/") + "/" + pkg.escaped()
	reqCtx, cancel := context.WithTimeout(ctx, npmPackumentTimeout)
	defer cancel()
	hdr := http.Header{"Accept": []string{"application/json"}}
	if hasCached && cached.Etag != nil && *cached.Etag != "" {
		hdr.Set("If-None-Match", *cached.Etag)
	}

	res, fetchErr := h.upstream.Do(reqCtx, http.MethodGet, upstreamURL, hdr)
	if fetchErr != nil {
		if hasCached {
			h.d.Log.Warn("npm proxy: upstream packument fetch failed; serving stale cache", "pkg", pkg.full, "error", fetchErr)
			return cached.Doc, nil
		}
		return "", refuse(http.StatusBadGateway, "upstream npm registry unreachable for "+pkg.full)
	}
	defer res.Body.Close()

	switch res.StatusCode {
	case http.StatusNotModified:
		if hasCached {
			var etag *string
			if v := strings.TrimSpace(res.Header.Get("ETag")); v != "" {
				etag = &v
			}
			_ = q.MirrorTouchNpmPackument(ctx, store.MirrorTouchNpmPackumentParams{
				Repository:  repository,
				PackageName: pkg.full,
				FetchedAt:   pgtype.Timestamptz{Time: now.UTC(), Valid: true},
				Etag:        etag,
			})
			return cached.Doc, nil
		}
		return "", refuse(http.StatusBadGateway, "upstream npm registry returned 304 without cached packument")
	case http.StatusOK:
		raw, readErr := proxyhttp.ReadCapped(res.Body, maxPackumentBytes)
		if readErr != nil || !isValidJSONObject(raw) {
			if hasCached {
				h.d.Log.Warn("npm proxy: upstream packument invalid; serving stale cache", "pkg", pkg.full)
				return cached.Doc, nil
			}
			return "", refuse(http.StatusBadGateway, "upstream npm packument is not valid JSON for "+pkg.full)
		}
		var etag *string
		if v := strings.TrimSpace(res.Header.Get("ETag")); v != "" {
			etag = &v
		}
		doc := string(raw)
		if err := q.MirrorUpsertNpmPackument(ctx, store.MirrorUpsertNpmPackumentParams{
			Repository:  repository,
			PackageName: pkg.full,
			Doc:         doc,
			Etag:        etag,
			FetchedAt:   pgtype.Timestamptz{Time: now.UTC(), Valid: true},
		}); err != nil {
			return "", err
		}
		return doc, nil
	case http.StatusNotFound:
		if hasCached {
			return cached.Doc, nil
		}
		return "", refuse(http.StatusNotFound, "no such package: "+pkg.full)
	default:
		if hasCached {
			h.d.Log.Warn("npm proxy: upstream packument status; serving stale cache", "pkg", pkg.full, "status", res.StatusCode)
			return cached.Doc, nil
		}
		return "", refuse(http.StatusBadGateway, "upstream npm registry error for "+pkg.full)
	}
}

func (h *registry) proxyPackument(w http.ResponseWriter, r *http.Request, repository string, pkg packageName, base string) error {
	doc, err := h.ensureProxyPackument(r.Context(), repository, pkg)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", jsonType)
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return nil
	}
	if err := rewritePackument(w, doc, base, pkg); err != nil {
		h.d.Log.Warn("npm proxy: streaming packument rewrite stopped", "pkg", pkg.full, "error", err)
	}
	return nil
}

func (h *registry) proxyDistTags(w http.ResponseWriter, r *http.Request, repository string, pkg packageName) error {
	doc, err := h.ensureProxyPackument(r.Context(), repository, pkg)
	if err != nil {
		return err
	}
	var top struct {
		DistTags json.RawMessage `json:"dist-tags"`
	}
	if err := json.Unmarshal([]byte(doc), &top); err != nil || len(top.DistTags) == 0 {
		sendJSON(w, http.StatusOK, []byte("{}"))
		return nil
	}
	sendJSON(w, http.StatusOK, top.DistTags)
	return nil
}

func (h *registry) proxyTarball(w http.ResponseWriter, r *http.Request, repository string, pkg packageName, version, file string) error {
	ctx := r.Context()
	q := h.d.Queries()
	row, err := q.NpmGetVersion(ctx, store.NpmGetVersionParams{
		Repository:  repository,
		PackageName: pkg.full,
		Version:     version,
	})
	if err == nil {
		f, _, openErr := h.d.Volume.OpenFile(row.TarballPath)
		if openErr == nil {
			defer f.Close()
			if touchErr := h.d.Files.Touch(ctx, row.TarballPath); touchErr != nil {
				h.d.Log.Warn("npm: the access time was not written", "path", row.TarballPath, "error", touchErr)
			}
			sendCachedTarball(w, r, f, row.SizeBytes, row.Sha256, row.Integrity, h.d.Config.DownloadStallTimeout, h.d.Log)
			return nil
		}
		if !errors.Is(openErr, blobfs.ErrNotFound) {
			return openErr
		}
		if !h.heal.Allow(repository + ":" + pkg.full + "@" + version) {
			return openErr
		}
		_ = DeleteProxyVersion(ctx, h.d, repository, pkg.full, version)
	} else if !isNoRows(err) {
		return err
	}

	tarballURL, manifestJSON := h.resolveUpstreamTarball(ctx, repository, pkg, version, file)
	reqCtx, cancel := context.WithTimeout(ctx, npmTarballTimeout)
	defer cancel()
	res, err := h.upstream.Do(reqCtx, http.MethodGet, tarballURL, nil)
	if err != nil {
		return refuse(http.StatusBadGateway, "upstream npm tarball fetch failed for "+pkg.full+"@"+version)
	}
	defer res.Body.Close()

	switch res.StatusCode {
	case http.StatusNotFound:
		return refuse(http.StatusNotFound, "no such version: "+pkg.full+"@"+version)
	case http.StatusOK:
	default:
		return refuse(http.StatusBadGateway, "upstream npm tarball error for "+pkg.full+"@"+version)
	}

	limit := h.d.Config.Limits.NPMPublish
	if res.ContentLength > limit {
		return tooLarge("the tarball", limit)
	}
	temp, err := h.d.Volume.Stage(ctx, res.Body, h.tarballOptions())
	var tooLargeErr *blobfs.TooLargeError
	if errors.As(err, &tooLargeErr) {
		return tooLarge("the tarball", tooLargeErr.Limit)
	}
	if err != nil {
		return refuse(http.StatusBadGateway, "upstream npm tarball stream failed for "+pkg.full+"@"+version)
	}
	defer temp.Discard()

	volPath, err := proxyTarballPath(repository, pkg, version)
	if err != nil {
		return err
	}
	integrity := integrityOf(temp)
	shasum := temp.Sum(blobfs.SHA1)
	if manifestJSON == "" {
		manifestJSON = `{"name":` + jsonString(pkg.full) + `,"version":` + jsonString(version) + `}`
	}

	_, _, err = h.d.Files.Publish(ctx, temp, files.New{
		Path:        volPath,
		Repository:  repository,
		ContentType: tarballType,
		Source:      files.SourceUpstream,
	}, func(q *store.Queries) error {
		if err := q.NpmLockPackage(ctx, store.NpmLockPackageParams{Repository: repository, PackageName: pkg.full}); err != nil {
			return err
		}
		_, err := q.NpmInsertVersion(ctx, store.NpmInsertVersionParams{
			Repository:   repository,
			PackageName:  pkg.full,
			Version:      version,
			TarballPath:  volPath,
			Integrity:    integrity,
			Shasum:       shasum,
			ManifestJson: manifestJSON,
		})
		return err
	})
	if err != nil {
		return err
	}

	row, err = q.NpmGetVersion(ctx, store.NpmGetVersionParams{
		Repository:  repository,
		PackageName: pkg.full,
		Version:     version,
	})
	if err != nil {
		return err
	}
	f, _, err := h.d.Volume.OpenFile(row.TarballPath)
	if err != nil {
		return err
	}
	defer f.Close()
	_ = h.d.Files.Touch(ctx, row.TarballPath)
	sendCachedTarball(w, r, f, row.SizeBytes, row.Sha256, row.Integrity, h.d.Config.DownloadStallTimeout, h.d.Log)
	return nil
}

func proxyTarballPath(repository string, pkg packageName, version string) (string, error) {
	segments := append(pkg.segments(), "-", pkg.tarballFile(version))
	return repositories.Path(repositories.NPMProxy, repository, segments...)
}

func (h *registry) resolveUpstreamTarball(ctx context.Context, repository string, pkg packageName, version, file string) (tarballURL, manifestJSON string) {
	fallback := strings.TrimRight(h.d.Config.Mirror.NPMUpstream, "/") + "/" + pkg.full + "/-/" + file
	doc, err := h.ensureProxyPackument(ctx, repository, pkg)
	if err != nil {
		return fallback, ""
	}
	verBytes, tarball, ok := extractPackumentVersion(doc, version)
	if !ok {
		return fallback, ""
	}
	manifestJSON = verBytes
	if tarball != "" {
		return tarball, manifestJSON
	}
	return fallback, manifestJSON
}

func extractPackumentVersion(doc, version string) (manifestJSON, tarball string, ok bool) {
	var parsed struct {
		Versions map[string]json.RawMessage `json:"versions"`
	}
	if err := json.Unmarshal([]byte(doc), &parsed); err != nil {
		return "", "", false
	}
	raw, exists := parsed.Versions[version]
	if !exists {
		return "", "", false
	}
	var ver struct {
		Dist struct {
			Tarball string `json:"tarball"`
		} `json:"dist"`
	}
	_ = json.Unmarshal(raw, &ver)
	return string(raw), ver.Dist.Tarball, true
}

func sendCachedTarball(w http.ResponseWriter, r *http.Request, f *os.File, size int64, sha256Hex, integrity string, stall time.Duration, log interface{ Debug(string, ...any) }) {
	header := w.Header()
	header.Set("Content-Type", tarballType)
	header.Set("ETag", `"`+sha256Hex+`"`)
	header.Set("Cache-Control", "public, max-age=31536000, immutable")
	header.Set("X-Npm-Integrity", integrity)
	if err := httpkit.SendFile(w, r, http.StatusOK, f, size, stall); err != nil && log != nil {
		log.Debug("npm: a tarball download stopped", "error", err)
	}
}

func isValidJSONObject(raw []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return false
	}
	d, ok := tok.(json.Delim)
	if !ok || d != '{' {
		return false
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return false
	}
	_, isMap := v.(map[string]any)
	return isMap
}

func jsonString(s string) string {
	var b bytes.Buffer
	writeString(&b, s)
	return b.String()
}

// rewritePackument streams doc into w in O(1) memory, rewriting only
// top-level versions.<version>.dist.tarball to <base>/<pkg.full>/-/<tarballFile>.
func rewritePackument(w io.Writer, doc, base string, pkg packageName) error {
	bw := bufio.NewWriterSize(w, 32*1024)
	type frame struct {
		isArray   bool
		expectKey bool
		key       string
	}
	var stack []frame
	n := len(doc)
	i := 0
	copyStart := 0
	flushTo := func(pos int) error {
		if pos > copyStart {
			if _, err := bw.WriteString(doc[copyStart:pos]); err != nil {
				return err
			}
			copyStart = pos
		}
		return nil
	}

	for i < n {
		c := doc[i]
		switch c {
		case ' ', '\t', '\r', '\n':
			i++
		case '{':
			stack = append(stack, frame{expectKey: true})
			i++
		case '}':
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
			i++
		case '[':
			stack = append(stack, frame{isArray: true})
			i++
		case ']':
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
			i++
		case ':':
			i++
		case ',':
			if top := len(stack) - 1; top >= 0 && !stack[top].isArray {
				stack[top].expectKey = true
				stack[top].key = ""
			}
			i++
		case '"':
			start := i
			i++
			for i < n {
				ch := doc[i]
				if ch == '\\' {
					i += 2
					continue
				}
				if ch == '"' {
					i++
					break
				}
				i++
			}
			top := len(stack) - 1
			if top >= 0 && !stack[top].isArray && stack[top].expectKey {
				var key string
				if err := json.Unmarshal([]byte(doc[start:i]), &key); err == nil {
					stack[top].key = key
				}
				stack[top].expectKey = false
				continue
			}
			if len(stack) == 4 &&
				!stack[0].isArray && stack[0].key == "versions" &&
				!stack[1].isArray &&
				!stack[2].isArray && stack[2].key == "dist" &&
				!stack[3].isArray && stack[3].key == "tarball" {
				if err := flushTo(start); err != nil {
					return err
				}
				var sb bytes.Buffer
				writeString(&sb, base+"/"+pkg.full+"/-/"+pkg.tarballFile(stack[1].key))
				if _, err := bw.Write(sb.Bytes()); err != nil {
					return err
				}
				copyStart = i
			}
		default:
			for i < n && doc[i] != ',' && doc[i] != '}' && doc[i] != ']' && doc[i] != ' ' && doc[i] != '\t' && doc[i] != '\r' && doc[i] != '\n' {
				i++
			}
		}
	}
	if err := flushTo(n); err != nil {
		return err
	}
	return bw.Flush()
}
