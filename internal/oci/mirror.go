package oci

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/distribution/distribution/v3"
	_ "github.com/distribution/distribution/v3/manifest/manifestlist"
	_ "github.com/distribution/distribution/v3/manifest/ocischema"
	_ "github.com/distribution/distribution/v3/manifest/schema2"
	"github.com/distribution/distribution/v3/registry/storage"
	"github.com/jackc/pgx/v5"
	"github.com/opencontainers/go-digest"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/proxyhttp"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

type cachedToken struct {
	token     string
	expiresAt time.Time
}

var defaultMirrorUpstreams = []struct {
	repo   string
	domain string
}{
	{"hub", "docker.io"},
	{"quay", "quay.io"},
	{"redhat", "registry.access.redhat.com"},
}

// SeedMirrorUpstreams inserts the default upstream registry domain mappings
// for seeded oci-mirror repositories if not yet present.
func SeedMirrorUpstreams(ctx context.Context, db app.DB) error {
	q := store.New(db)
	for _, u := range defaultMirrorUpstreams {
		if err := q.MirrorUpsertOciUpstream(ctx, store.MirrorUpsertOciUpstreamParams{
			Repository: u.repo,
			Domain:     u.domain,
		}); err != nil {
			return err
		}
	}
	return nil
}

func (g *Registry) currentTime() time.Time {
	if g.now != nil {
		return g.now()
	}
	return time.Now()
}

func (g *Registry) normalizeMirrorImage(ctx context.Context, repository, image string) string {
	if strings.Contains(image, "/") {
		return image
	}
	domain, _, err := g.upstreamForRepo(ctx, repository)
	if err == nil && domain == "docker.io" {
		return "library/" + image
	}
	if err != nil && repository == "hub" {
		return "library/" + image
	}
	return image
}

func (g *Registry) upstreamForRepo(ctx context.Context, repository string) (domain, baseURL string, err error) {
	u, err := g.queries().MirrorGetOciUpstream(ctx, repository)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", "", fmt.Errorf("oci: no upstream domain registered for mirror repository %q", repository)
		}
		return "", "", err
	}
	domain = u.Domain
	if g.mirror.OCIEndpointOverride != "" {
		return domain, strings.TrimRight(g.mirror.OCIEndpointOverride, "/"), nil
	}
	if domain == "docker.io" {
		return domain, "https://registry-1.docker.io", nil
	}
	return domain, "https://" + domain, nil
}

// readMirrorManifest serves GET and HEAD for an oci-mirror manifest or index.
func (g *Registry) readMirrorManifest(w http.ResponseWriter, r *http.Request, rt route) {
	ctx := r.Context()
	repository, image, _ := split(rt.name)
	dgst, err := digest.Parse(rt.ref)
	isDigest := err == nil

	repo, err := g.repository(ctx, rt.name)
	if err != nil {
		g.log.Error("oci: open mirror repository", "name", rt.name, "error", err)
		writeError(w, http.StatusInternalServerError, "UNKNOWN", "the repository could not be opened", nil)
		return
	}
	ms, err := repo.Manifests(ctx, storage.SkipLayerVerification())
	if err != nil {
		g.log.Error("oci: open mirror manifests", "name", rt.name, "error", err)
		writeError(w, http.StatusInternalServerError, "UNKNOWN", "the manifests could not be opened", nil)
		return
	}

	// Immutable digest requests hit local store directly when present.
	if isDigest {
		if ok, err := ms.Exists(ctx, dgst); err == nil && ok {
			g.readManifest(w, r, rt)
			return
		}
		if r.Method == http.MethodHead {
			g.proxyManifestHead(w, r, rt, repository, image)
			return
		}
		g.fetchAndStoreMirrorManifest(w, r, rt, repo, ms, repository, image, "")
		return
	}

	// Mutable tag requests check local store + tag-check TTL.
	tags := repo.Tags(ctx)
	localDesc, tagErr := tags.Get(ctx, rt.ref)
	hasLocal := tagErr == nil
	if hasLocal {
		check, chkErr := g.queries().MirrorGetOciTagCheck(ctx, store.MirrorGetOciTagCheckParams{
			Repository: repository, ImageName: image, Tag: rt.ref,
		})
		ttl := g.mirror.OCITagTTL
		if ttl <= 0 {
			ttl = time.Hour
		}
		if chkErr == nil && g.currentTime().Sub(check.Time) < ttl {
			g.readManifest(w, r, rt)
			return
		}
	}

	// Either absent locally or tag check expired: revalidate via upstream HEAD if we have a local copy.
	if hasLocal {
		same, upstreamFound, headRes, upErr := g.headUpstreamManifest(ctx, repository, image, rt.ref, localDesc.Digest.String())
		if headRes != nil && headRes.Body != nil {
			headRes.Body.Close()
		}
		switch {
		case upErr == nil && same:
			_ = g.queries().MirrorUpsertOciTagCheck(ctx, store.MirrorUpsertOciTagCheckParams{
				Repository: repository, ImageName: image, Tag: rt.ref, CheckedAt: stamp(g.currentTime()),
			})
			g.readManifest(w, r, rt)
			return
		case upErr != nil:
			g.log.Warn("oci: mirror manifest revalidation failed, serving stale local copy", "name", rt.name, "tag", rt.ref, "error", upErr)
			g.readManifest(w, r, rt)
			return
		case !upstreamFound:
			writeError(w, http.StatusNotFound, "MANIFEST_UNKNOWN", "manifest unknown", map[string]any{"name": rt.name, "reference": rt.ref})
			return
		default:
			// Tag moved upstream to a different digest.
			if r.Method == http.MethodHead && headRes != nil {
				writeHeadFromUpstream(w, headRes)
				return
			}
			g.fetchAndStoreMirrorManifest(w, r, rt, repo, ms, repository, image, localDesc.Digest.String())
			return
		}
	}

	if r.Method == http.MethodHead {
		g.proxyManifestHead(w, r, rt, repository, image)
		return
	}
	g.fetchAndStoreMirrorManifest(w, r, rt, repo, ms, repository, image, "")
}

func (g *Registry) headUpstreamManifest(ctx context.Context, repository, image, ref, localDigest string) (same bool, found bool, res *http.Response, err error) {
	_, baseURL, err := g.upstreamForRepo(ctx, repository)
	if err != nil {
		return false, false, nil, err
	}
	timeout := g.mirror.OCIManifestTimeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	res, err = g.sendAuthenticated(reqCtx, baseURL, http.MethodHead, "/v2/"+image+"/manifests/"+ref, manifestTypes, image)
	if err != nil {
		return false, false, nil, err
	}
	if res.StatusCode == http.StatusNotFound {
		return false, false, res, nil
	}
	if res.StatusCode != http.StatusOK {
		return false, false, res, fmt.Errorf("upstream HEAD returned %d", res.StatusCode)
	}
	upDigest := strings.TrimSpace(res.Header.Get("Docker-Content-Digest"))
	return upDigest != "" && upDigest == localDigest, true, res, nil
}

func (g *Registry) proxyManifestHead(w http.ResponseWriter, r *http.Request, rt route, repository, image string) {
	_, found, res, err := g.headUpstreamManifest(r.Context(), repository, image, rt.ref, "")
	if res != nil && res.Body != nil {
		defer res.Body.Close()
	}
	if err != nil {
		writeError(w, http.StatusBadGateway, "UNAVAILABLE", "upstream registry error", map[string]any{"error": err.Error()})
		return
	}
	if !found {
		writeError(w, http.StatusNotFound, "MANIFEST_UNKNOWN", "manifest unknown", map[string]any{"name": rt.name, "reference": rt.ref})
		return
	}
	writeHeadFromUpstream(w, res)
}

func writeHeadFromUpstream(w http.ResponseWriter, res *http.Response) {
	h := w.Header()
	h.Set("Docker-Distribution-Api-Version", "registry/2.0")
	if ct := res.Header.Get("Content-Type"); ct != "" {
		h.Set("Content-Type", ct)
	}
	if dgst := res.Header.Get("Docker-Content-Digest"); dgst != "" {
		h.Set("Docker-Content-Digest", dgst)
	}
	if cl := res.Header.Get("Content-Length"); cl != "" {
		h.Set("Content-Length", cl)
	}
	w.WriteHeader(http.StatusOK)
}

func (g *Registry) fetchAndStoreMirrorManifest(w http.ResponseWriter, r *http.Request, rt route, repo distribution.Repository, ms distribution.ManifestService, repository, image, staleFallbackDigest string) {
	ctx := r.Context()
	_, baseURL, err := g.upstreamForRepo(ctx, repository)
	if err != nil {
		writeError(w, http.StatusBadGateway, "UNAVAILABLE", err.Error(), nil)
		return
	}
	timeout := g.mirror.OCIManifestTimeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	res, err := g.sendAuthenticated(reqCtx, baseURL, http.MethodGet, "/v2/"+image+"/manifests/"+rt.ref, manifestTypes, image)
	if err != nil {
		if staleFallbackDigest != "" {
			g.log.Warn("oci: mirror manifest fetch failed, serving stale local copy", "name", rt.name, "error", err)
			g.readManifest(w, r, rt)
			return
		}
		writeError(w, http.StatusBadGateway, "UNAVAILABLE", "upstream registry error", map[string]any{"error": err.Error()})
		return
	}
	defer res.Body.Close()

	if res.StatusCode == http.StatusNotFound {
		writeError(w, http.StatusNotFound, "MANIFEST_UNKNOWN", "manifest unknown", map[string]any{"name": rt.name, "reference": rt.ref})
		return
	}
	if res.StatusCode != http.StatusOK {
		if staleFallbackDigest != "" {
			g.log.Warn("oci: mirror manifest fetch returned non-200, serving stale local copy", "name", rt.name, "status", res.StatusCode)
			g.readManifest(w, r, rt)
			return
		}
		writeError(w, http.StatusBadGateway, "UNAVAILABLE", "upstream registry returned "+strconv.Itoa(res.StatusCode), nil)
		return
	}

	limit := g.limits.OCIManifest
	if limit <= 0 {
		limit = 4 << 20
	}
	raw, err := proxyhttp.ReadCapped(res.Body, limit)
	if err != nil {
		writeError(w, http.StatusBadGateway, "UNAVAILABLE", "upstream manifest exceeded size limit or failed", nil)
		return
	}
	ct := res.Header.Get("Content-Type")
	if ct == "" {
		ct = typeOCIManifest
	}
	manifest, desc, err := distribution.UnmarshalManifest(ct, raw)
	if err != nil {
		writeError(w, http.StatusBadGateway, "MANIFEST_INVALID", "invalid upstream manifest", map[string]any{"error": err.Error()})
		return
	}
	if wantDigest, dErr := digest.Parse(rt.ref); dErr == nil && desc.Digest != wantDigest {
		writeError(w, http.StatusBadGateway, "DIGEST_INVALID", "upstream manifest digest mismatch", nil)
		return
	}
	if hdrDgst := strings.TrimSpace(res.Header.Get("Docker-Content-Digest")); hdrDgst != "" && hdrDgst != desc.Digest.String() {
		writeError(w, http.StatusBadGateway, "DIGEST_INVALID", "upstream Docker-Content-Digest mismatch", nil)
		return
	}

	_, isDigestErr := digest.Parse(rt.ref)
	isTag := isDigestErr != nil

	conn, release, err := g.lockStore(ctx, true)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "UNAVAILABLE", "store lock unavailable", nil)
		return
	}
	defer release()

	var opts []distribution.ManifestServiceOption
	if isTag {
		opts = append(opts, distribution.WithTag(rt.ref))
	}
	if _, err := ms.Put(context.WithoutCancel(ctx), manifest, opts...); err != nil {
		g.log.Error("oci: store mirror manifest", "name", rt.name, "error", err)
		writeError(w, http.StatusInternalServerError, "UNKNOWN", "failed to store manifest", nil)
		return
	}
	if isTag {
		if err := repo.Tags(context.WithoutCancel(ctx)).Tag(context.WithoutCancel(ctx), rt.ref, desc); err != nil {
			g.log.Error("oci: tag mirror manifest", "name", rt.name, "tag", rt.ref, "error", err)
			writeError(w, http.StatusInternalServerError, "UNKNOWN", "failed to tag manifest", nil)
			return
		}
	}
	tag := ""
	if isTag {
		tag = rt.ref
	}
	if err := g.recordOn(context.WithoutCancel(ctx), conn, stored{
		repository:  repository,
		image:       image,
		tag:         tag,
		digest:      desc.Digest.String(),
		contentType: ct,
		raw:         raw,
		by:          nil,
		source:      SourceUpstream,
	}); err != nil {
		g.log.Error("oci: record mirror manifest", "name", rt.name, "error", err)
		writeError(w, http.StatusInternalServerError, "UNKNOWN", "failed to record manifest", nil)
		return
	}
	if isTag {
		_ = g.queries().MirrorUpsertOciTagCheck(context.WithoutCancel(ctx), store.MirrorUpsertOciTagCheckParams{
			Repository: repository, ImageName: image, Tag: tag, CheckedAt: stamp(g.currentTime()),
		})
	}

	h := w.Header()
	h.Set("Content-Type", ct)
	h.Set("Docker-Content-Digest", desc.Digest.String())
	h.Set("Docker-Distribution-Api-Version", "registry/2.0")
	h.Set("Content-Length", strconv.Itoa(len(raw)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

// readMirrorBlob serves GET and HEAD for an oci-mirror blob, streaming missed
// blobs directly to disk and into distribution's digest store.
func (g *Registry) readMirrorBlob(w http.ResponseWriter, r *http.Request, rt route) {
	ctx := r.Context()
	dgst, err := digest.Parse(rt.dgst)
	if err != nil {
		writeError(w, http.StatusBadRequest, "DIGEST_INVALID", "invalid digest", map[string]any{"digest": rt.dgst})
		return
	}
	repo, err := g.repository(ctx, rt.name)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "UNKNOWN", "the repository could not be opened", nil)
		return
	}
	if _, err := repo.Blobs(ctx).Stat(ctx, dgst); err == nil {
		g.readBlob(w, r, rt)
		return
	}

	repository, image, _ := split(rt.name)
	_, baseURL, err := g.upstreamForRepo(ctx, repository)
	if err != nil {
		writeError(w, http.StatusBadGateway, "UNAVAILABLE", err.Error(), nil)
		return
	}

	if r.Method == http.MethodHead {
		timeout := g.mirror.OCIManifestTimeout
		if timeout <= 0 {
			timeout = 30 * time.Second
		}
		reqCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		res, err := g.sendAuthenticated(reqCtx, baseURL, http.MethodHead, "/v2/"+image+"/blobs/"+dgst.String(), "", image)
		if err != nil {
			writeError(w, http.StatusBadGateway, "UNAVAILABLE", "upstream registry error", nil)
			return
		}
		defer res.Body.Close()
		if res.StatusCode == http.StatusNotFound {
			writeError(w, http.StatusNotFound, "BLOB_UNKNOWN", "blob unknown", map[string]any{"digest": dgst.String()})
			return
		}
		if res.StatusCode != http.StatusOK {
			writeError(w, http.StatusBadGateway, "UNAVAILABLE", "upstream blob HEAD returned "+strconv.Itoa(res.StatusCode), nil)
			return
		}
		h := w.Header()
		h.Set("Docker-Distribution-Api-Version", "registry/2.0")
		h.Set("Content-Type", "application/octet-stream")
		h.Set("Docker-Content-Digest", dgst.String())
		if cl := res.Header.Get("Content-Length"); cl != "" {
			h.Set("Content-Length", cl)
		}
		w.WriteHeader(http.StatusOK)
		return
	}

	// Stream upstream GET directly into a staged temp file while computing SHA-256.
	timeout := g.mirror.OCIBlobTimeout
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	res, err := g.sendAuthenticated(reqCtx, baseURL, http.MethodGet, "/v2/"+image+"/blobs/"+dgst.String(), "", image)
	if err != nil {
		writeError(w, http.StatusBadGateway, "UNAVAILABLE", "upstream registry error", nil)
		return
	}
	defer res.Body.Close()

	if res.StatusCode == http.StatusNotFound {
		writeError(w, http.StatusNotFound, "BLOB_UNKNOWN", "blob unknown", map[string]any{"digest": dgst.String()})
		return
	}
	if res.StatusCode != http.StatusOK {
		writeError(w, http.StatusBadGateway, "UNAVAILABLE", "upstream blob GET returned "+strconv.Itoa(res.StatusCode), nil)
		return
	}

	limit := g.limits.OCILayer
	if limit <= 0 {
		limit = 1 << 30
	}
	temp, err := g.volume.Stage(ctx, res.Body, blobfs.WriteOptions{
		MaxBytes: limit,
		SHA256:   dgst.Hex(),
	})
	if err != nil {
		switch {
		case errors.Is(err, blobfs.ErrDigestMismatch):
			writeError(w, http.StatusBadGateway, "DIGEST_INVALID", "upstream blob digest mismatch", nil)
		default:
			var tooLarge *blobfs.TooLargeError
			if errors.As(err, &tooLarge) {
				writeError(w, http.StatusBadGateway, "SIZE_INVALID", "upstream blob exceeds layer limit", nil)
			} else {
				writeError(w, http.StatusBadGateway, "UNAVAILABLE", "failed streaming upstream blob", nil)
			}
		}
		return
	}
	defer temp.Discard()

	if err := g.storeBlob(ctx, repo, dgst, temp); err != nil {
		g.log.Error("oci: commit mirrored blob", "name", rt.name, "digest", dgst.String(), "error", err)
		writeError(w, http.StatusInternalServerError, "UNKNOWN", "failed storing mirrored blob", nil)
		return
	}
	g.readBlob(w, r, rt)
}

func (g *Registry) sendAuthenticated(ctx context.Context, baseURL, method, reqPath, accept, remoteImage string) (*http.Response, error) {
	targetURL := baseURL + reqPath
	cacheKey := baseURL + "|" + remoteImage

	makeHeaders := func(tok string) http.Header {
		h := http.Header{}
		if accept != "" {
			h.Set("Accept", accept)
		}
		if tok != "" {
			h.Set("Authorization", "Bearer "+tok)
		}
		return h
	}

	res, err := g.upstream.Do(ctx, method, targetURL, makeHeaders(g.cachedBearer(cacheKey)))
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusUnauthorized {
		return res, nil
	}
	wwwAuth := res.Header.Get("WWW-Authenticate")
	realm, service, scope, ok := parseBearerChallenge(wwwAuth)
	if !ok {
		return res, nil
	}
	res.Body.Close()

	if scope == "" && remoteImage != "" {
		scope = "repository:" + remoteImage + ":pull"
	}
	tok, err := g.fetchBearerToken(ctx, cacheKey, realm, service, scope)
	if err != nil {
		return nil, err
	}
	return g.upstream.Do(ctx, method, targetURL, makeHeaders(tok))
}

func (g *Registry) cachedBearer(key string) string {
	g.tokenMu.Lock()
	defer g.tokenMu.Unlock()
	if c, ok := g.tokens[key]; ok && g.currentTime().Before(c.expiresAt) {
		return c.token
	}
	return ""
}

func (g *Registry) fetchBearerToken(ctx context.Context, cacheKey, realm, service, scope string) (string, error) {
	u, err := url.Parse(realm)
	if err != nil {
		return "", err
	}
	q := u.Query()
	if service != "" {
		q.Set("service", service)
	}
	if scope != "" {
		q.Set("scope", scope)
	}
	u.RawQuery = q.Encode()

	res, err := g.upstream.Do(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("bearer token endpoint %s returned %d", realm, res.StatusCode)
	}
	raw, err := proxyhttp.ReadCapped(res.Body, 1<<20)
	if err != nil {
		return "", err
	}
	var payload struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return "", err
	}
	tok := payload.Token
	if tok == "" {
		tok = payload.AccessToken
	}
	if tok == "" {
		return "", errors.New("bearer token endpoint returned empty token")
	}
	ttl := 60 * time.Second
	if payload.ExpiresIn > 0 {
		d := time.Duration(payload.ExpiresIn) * time.Second
		if d > 30*time.Second {
			ttl = d - 30*time.Second
		} else {
			ttl = d / 2
		}
	}
	if ttl < 5*time.Second {
		ttl = 5 * time.Second
	}

	g.tokenMu.Lock()
	g.tokens[cacheKey] = cachedToken{token: tok, expiresAt: g.currentTime().Add(ttl)}
	g.tokenMu.Unlock()
	return tok, nil
}

func parseBearerChallenge(header string) (realm, service, scope string, ok bool) {
	if len(header) < len("Bearer ") || !strings.EqualFold(header[:len("Bearer ")], "Bearer ") {
		return "", "", "", false
	}
	rest := header[len("Bearer "):]
	for rest != "" {
		rest = strings.TrimLeft(rest, ", \t")
		eq := strings.IndexByte(rest, '=')
		if eq < 0 {
			break
		}
		key := strings.ToLower(strings.TrimSpace(rest[:eq]))
		rest = strings.TrimLeft(rest[eq+1:], " \t")
		var val string
		if strings.HasPrefix(rest, `"`) {
			rest = rest[1:]
			end := strings.IndexByte(rest, '"')
			if end < 0 {
				break
			}
			val = rest[:end]
			rest = rest[end+1:]
		} else {
			end := strings.IndexByte(rest, ',')
			if end < 0 {
				val = strings.TrimSpace(rest)
				rest = ""
			} else {
				val = strings.TrimSpace(rest[:end])
				rest = rest[end+1:]
			}
		}
		switch key {
		case "realm":
			realm = val
		case "service":
			service = val
		case "scope":
			scope = val
		}
	}
	return realm, service, scope, realm != ""
}
