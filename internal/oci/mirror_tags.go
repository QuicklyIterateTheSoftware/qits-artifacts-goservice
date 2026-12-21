package oci

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/proxyhttp"
)

// mirrorTagPagesMax bounds the walk over an upstream's paged tag list. A
// registry that pages by 50 still lists 10000 tags within it.
const mirrorTagPagesMax = 200

// mirrorTagPageBytes bounds one page of an upstream's tag list.
const mirrorTagPageBytes = 8 << 20

// cachedTagList is the upstream tag list of one mirrored image, kept until
// expiresAt.
type cachedTagList struct {
	tags      []string
	expiresAt time.Time
}

// listMirrorTags answers GET /v2/<name>/tags/list for an oci-mirror
// repository: the tags the upstream registry lists for the image, merged
// with the tags in the local store (what was pulled through the mirror),
// sorted and paged by the client's n and last exactly as listTags pages.
// The upstream list is kept in memory for Mirror.OCITagListTTL.
//
// An upstream that fails (transport error, timeout, refused credential, an
// answer other than 200 or 404, a body that does not parse) is logged and
// contributes nothing: the answer is the local tags, 200. An upstream 404
// contributes nothing either, so an image unknown everywhere answers 200
// with an empty list, as a hosted image nobody pushed does.
func (g *Registry) listMirrorTags(w http.ResponseWriter, r *http.Request, rt route) {
	limit, ok := tagLimit(w, r)
	if !ok {
		return
	}
	set := map[string]struct{}{}
	if !g.addLocalTags(w, r, rt, set) {
		return
	}
	repository, image, _ := split(rt.name)
	upstream, err := g.upstreamTags(r.Context(), repository, image)
	if err != nil {
		g.log.Warn("oci: could not list the upstream tags of a mirrored image, answering the local tags", "name", rt.name, "error", err)
	}
	for _, t := range upstream {
		set[t] = struct{}{}
	}
	writeTagPage(w, r, rt, set, limit)
}

// upstreamTags is the upstream registry's tag list of one image, from the
// cache while it is fresh. An image the upstream does not know has no tags.
// Only a complete answer (or a 404) is cached; an error is not.
func (g *Registry) upstreamTags(ctx context.Context, repository, image string) ([]string, error) {
	image = g.normalizeMirrorImage(ctx, repository, image)
	key := repository + "/" + image
	now := g.currentTime()
	g.tagListMu.Lock()
	c, ok := g.tagLists[key]
	g.tagListMu.Unlock()
	if ok && now.Before(c.expiresAt) {
		return c.tags, nil
	}

	tags, err := g.fetchUpstreamTags(ctx, repository, image)
	if err != nil {
		return nil, err
	}
	ttl := g.mirror.OCITagListTTL
	if ttl <= 0 {
		ttl = time.Hour
	}
	g.tagListMu.Lock()
	if g.tagLists == nil {
		g.tagLists = map[string]cachedTagList{}
	}
	g.tagLists[key] = cachedTagList{tags: tags, expiresAt: g.currentTime().Add(ttl)}
	g.tagListMu.Unlock()
	return tags, nil
}

// fetchUpstreamTags walks GET /v2/<image>/tags/list on the upstream, page
// by page along its Link rel="next", within one OCIManifestTimeout and at
// most mirrorTagPagesMax pages.
func (g *Registry) fetchUpstreamTags(ctx context.Context, repository, image string) ([]string, error) {
	_, baseURL, err := g.upstreamForRepo(ctx, repository)
	if err != nil {
		return nil, err
	}
	timeout := g.mirror.OCIManifestTimeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	tags := []string{}
	reqPath := "/v2/" + image + "/tags/list"
	seen := map[string]bool{}
	for page := 0; ; page++ {
		if page >= mirrorTagPagesMax {
			return nil, fmt.Errorf("the upstream tag list has more than %d pages", mirrorTagPagesMax)
		}
		if seen[reqPath] {
			return nil, fmt.Errorf("the upstream tag list links back to %s", reqPath)
		}
		seen[reqPath] = true
		res, err := g.sendAuthenticated(reqCtx, baseURL, http.MethodGet, reqPath, "application/json", image)
		if err != nil {
			return nil, err
		}
		if res.StatusCode == http.StatusNotFound && page == 0 {
			res.Body.Close()
			return []string{}, nil
		}
		if res.StatusCode != http.StatusOK {
			res.Body.Close()
			return nil, fmt.Errorf("upstream GET %s returned %s", reqPath, strconv.Itoa(res.StatusCode))
		}
		raw, err := proxyhttp.ReadCapped(res.Body, mirrorTagPageBytes)
		res.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("upstream GET %s: %w", reqPath, err)
		}
		var body tagPage
		if err := json.Unmarshal(raw, &body); err != nil {
			return nil, fmt.Errorf("upstream GET %s: unparsable tag list: %w", reqPath, err)
		}
		tags = append(tags, body.Tags...)
		next, err := nextTagsPath(res.Header.Get("Link"), baseURL, reqPath)
		if err != nil {
			return nil, err
		}
		if next == "" {
			return tags, nil
		}
		reqPath = next
	}
}

// nextTagsPath is the path (and query), below baseURL, of the page a Link
// header names as rel="next"; "" when it names none. The target may be a
// path (taken below baseURL, as the first request's path is), another
// relative reference (resolved against the current page) or an absolute
// URL; a target outside baseURL is refused, so the walk never leaves the
// upstream (and never carries its bearer elsewhere).
func nextTagsPath(link, baseURL, current string) (string, error) {
	target := nextLink(link)
	if target == "" {
		return "", nil
	}
	if strings.HasPrefix(target, "/") && !strings.HasPrefix(target, "//") {
		return target, nil
	}
	cur, err := url.Parse(baseURL + current)
	if err != nil {
		return "", err
	}
	ref, err := url.Parse(target)
	if err != nil {
		return "", fmt.Errorf("upstream Link %q: %w", target, err)
	}
	abs := cur.ResolveReference(ref)
	base, err := url.Parse(baseURL)
	if err != nil {
		return "", err
	}
	if !strings.EqualFold(abs.Scheme, base.Scheme) || !strings.EqualFold(abs.Host, base.Host) {
		return "", fmt.Errorf("upstream Link %q leaves the upstream %s", target, base.Host)
	}
	// Same host: what follows baseURL's own path is the request path.
	rest, ok := strings.CutPrefix(abs.RequestURI(), base.EscapedPath())
	if !ok || !strings.HasPrefix(rest, "/") {
		return "", fmt.Errorf("upstream Link %q is not below %s", target, baseURL)
	}
	return rest, nil
}

// nextLink is the target of the rel="next" entry of a Link header, "" when
// there is none.
func nextLink(header string) string {
	for entry := range strings.SplitSeq(header, ",") {
		entry = strings.TrimSpace(entry)
		open, closing := strings.IndexByte(entry, '<'), strings.IndexByte(entry, '>')
		if open != 0 || closing < open {
			continue
		}
		target := entry[open+1 : closing]
		for param := range strings.SplitSeq(entry[closing+1:], ";") {
			k, v, ok := strings.Cut(strings.TrimSpace(param), "=")
			if !ok || !strings.EqualFold(strings.TrimSpace(k), "rel") {
				continue
			}
			for rel := range strings.FieldsSeq(strings.Trim(strings.TrimSpace(v), `"`)) {
				if strings.EqualFold(rel, "next") {
					return target
				}
			}
		}
	}
	return ""
}
