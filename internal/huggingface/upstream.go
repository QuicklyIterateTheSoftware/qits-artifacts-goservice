package huggingface

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	maxHops = 5
	// maxDepth is how deep a document may nest.
	maxDepth = 100
)

// allowed reports whether the upstream may send this service to u.
func (h *handler) allowed(u *url.URL) bool {
	base, err := url.Parse(h.d.Config.Mirror.HuggingFaceUpstream)
	if err != nil {
		return false
	}
	if u.Scheme == base.Scheme && u.Host == base.Host {
		return true
	}
	if u.Scheme != "https" && u.Scheme != base.Scheme {
		return false
	}
	return slices.ContainsFunc(h.d.Config.Mirror.HuggingFaceRedirectHosts, func(host string) bool {
		return u.Host == host || strings.HasPrefix(host, ".") && strings.HasSuffix(u.Host, host)
	})
}

// follow asks the upstream and goes after its redirects, to allowed hosts
// only. final, optional, says that an answer is wanted although it is a
// redirect. No error names a URL: a redirect goes to a signed one.
func (h *handler) follow(ctx context.Context, method, target string, header http.Header, final func(*http.Response) bool) (*http.Response, error) {
	for range maxHops {
		u, err := url.Parse(target)
		if err != nil {
			return nil, errors.New("huggingface: the upstream URL cannot be read")
		}
		if !h.allowed(u) {
			return nil, fmt.Errorf("huggingface: a redirect to %s://%s is not allowed", u.Scheme, u.Host)
		}
		res, err := h.upstream.Do(ctx, method, target, header)
		if err != nil {
			var ue *url.Error
			if errors.As(err, &ue) {
				err = fmt.Errorf("huggingface: %s to %s: %w", method, u.Host, ue.Err)
			}
			return nil, err
		}
		to := res.Header.Get("Location")
		if res.StatusCode/100 != 3 || to == "" || final != nil && final(res) {
			return res, nil
		}
		res.Body.Close()
		next, err := u.Parse(to)
		if err != nil {
			return nil, errors.New("huggingface: the upstream redirects to no URL")
		}
		target = next.String()
	}
	return nil, errors.New("huggingface: too many redirects")
}

// refusal makes an error of an upstream answer that brings nothing.
func refusal(res *http.Response) error {
	code, message := res.Header.Get("X-Error-Code"), res.Header.Get("X-Error-Message")
	switch res.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		// So the hub answers for an unknown model.
		if code == "" {
			code, message = "RepoNotFound", "the model does not exist, or is not public"
		}
	case http.StatusNotFound, http.StatusGone:
	default:
		return fmt.Errorf("huggingface: the upstream answered %d", res.StatusCode)
	}
	if message == "" {
		message = "not found"
	}
	return &refused{code, message}
}

// slot waits for one of the few places to talk to the upstream.
func (h *handler) slot(ctx context.Context) (release func(), err error) {
	select {
	case h.slots <- struct{}{}:
		return func() { <-h.slots }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func escape(path string) string {
	segments := strings.Split(path, "/")
	for i, s := range segments {
		segments[i] = url.PathEscape(s)
	}
	return strings.Join(segments, "/")
}

// document is an API answer as hf_document holds it.
type document struct {
	body []byte // gzip
	// next is the query of the next page. Nil: there is none.
	next *string
}

// download reads an API answer. Its path is below /api/models/. sha is the
// commit that an info names.
func (h *handler) download(ctx context.Context, path string, timeout time.Duration) (doc document, sha string, err error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	release, err := h.slot(ctx)
	if err != nil {
		return document{}, "", err
	}
	defer release()
	res, err := h.follow(ctx, http.MethodGet, h.d.Config.Mirror.HuggingFaceUpstream+"/api/models/"+path, nil, nil)
	if err != nil {
		return document{}, "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return document{}, "", refusal(res)
	}
	if doc.next, err = nextQuery(res.Header); err != nil {
		return document{}, "", err
	}
	var packed bytes.Buffer
	zip := gzip.NewWriter(&packed)
	sha, err = copyJSON(zip, http.MaxBytesReader(nil, res.Body, h.d.Config.Limits.HuggingFaceDocument))
	if err != nil {
		return document{}, "", fmt.Errorf("huggingface: the upstream's document: %w", err)
	}
	if err := zip.Close(); err != nil {
		return document{}, "", err
	}
	doc.body = packed.Bytes()
	return doc, sha, nil
}

// copyJSON copies a JSON document without its "xetHash" keys, token by token,
// so that it is never in memory as a whole. sha is the "sha" of the outermost
// object.
func copyJSON(w io.Writer, r io.Reader) (sha string, err error) {
	dec := json.NewDecoder(r)
	dec.UseNumber()
	write := func(v any) error {
		b, err := json.Marshal(v)
		if err == nil {
			_, err = w.Write(b)
		}
		return err
	}
	var value func(t json.Token, depth int) error
	value = func(t json.Token, depth int) error {
		open, nested := t.(json.Delim)
		if !nested {
			return write(t)
		}
		if depth == maxDepth {
			return errors.New("nested too deep")
		}
		io.WriteString(w, open.String())
		comma := ""
		for dec.More() {
			t, err := dec.Token()
			if err != nil {
				return err
			}
			if t == "xetHash" && open == '{' {
				var skipped json.RawMessage
				if err := dec.Decode(&skipped); err != nil {
					return err
				}
				continue
			}
			io.WriteString(w, comma)
			comma = ","
			if open == '{' {
				key := t
				if err := write(key); err != nil {
					return err
				}
				io.WriteString(w, ":")
				if t, err = dec.Token(); err != nil {
					return err
				}
				if depth == 0 && key == "sha" {
					sha, _ = t.(string)
				}
			}
			if err := value(t, depth+1); err != nil {
				return err
			}
		}
		end, err := dec.Token()
		if err != nil {
			return err
		}
		_, err = fmt.Fprint(w, end)
		return err
	}
	t, err := dec.Token()
	if err != nil {
		return "", err
	}
	if _, nested := t.(json.Delim); !nested {
		return "", errors.New("neither an object nor a list")
	}
	return sha, value(t, 0)
}

var nextLink = regexp.MustCompile(`<([^>]*)>\s*;\s*rel="?next"?`)

// nextQuery is the query of the next page, from the Link header.
func nextQuery(header http.Header) (*string, error) {
	m := nextLink.FindStringSubmatch(strings.Join(header.Values("Link"), ", "))
	if m == nil {
		return nil, nil
	}
	u, err := url.Parse(m[1])
	if err != nil {
		return nil, errors.New("huggingface: the next page has no URL")
	}
	query, err := pageQuery(u.Query())
	if err != nil {
		return nil, err
	}
	return &query, nil
}

// pageQuery is the one spelling of a tree query. The client writes the
// booleans in lower case, others as True and False. A parameter that is not
// known here is left out: it neither goes to the upstream nor makes a second
// copy of the page.
func pageQuery(in url.Values) (string, error) {
	out := url.Values{}
	for _, name := range []string{"recursive", "expand"} {
		if v := in.Get(name); v != "" {
			b, err := strconv.ParseBool(v)
			if err != nil {
				return "", errBadQuery
			}
			if b {
				out.Set(name, "true")
			}
		}
	}
	if v := in.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return "", errBadQuery
		}
		out.Set("limit", strconv.Itoa(min(n, 1000)))
	}
	if v := in.Get("cursor"); v != "" {
		out.Set("cursor", v)
	}
	return out.Encode(), nil
}

// blobInfo is what the upstream tells about a file.
type blobInfo struct {
	digest string // sha256, or git blob id
	size   int64
}

var digestOf = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// describe asks for the headers of a file. They are on the first answer, a
// redirect to where the bytes are.
func (h *handler) describe(ctx context.Context, c commit, path string) (blobInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	release, err := h.slot(ctx)
	if err != nil {
		return blobInfo{}, err
	}
	defer release()
	res, err := h.follow(ctx, http.MethodHead, h.fileURL(c, path), http.Header{"Accept-Encoding": {"identity"}},
		func(res *http.Response) bool { return res.Header.Get("X-Repo-Commit") != "" })
	if err != nil {
		return blobInfo{}, err
	}
	defer res.Body.Close()
	if res.StatusCode >= 400 {
		return blobInfo{}, refusal(res)
	}
	if got := res.Header.Get("X-Repo-Commit"); got != c.id {
		return blobInfo{}, fmt.Errorf("huggingface: the upstream answered with commit %q for %s", got, c.id)
	}
	etag, length := res.Header.Get("X-Linked-Etag"), res.Header.Get("X-Linked-Size")
	if etag == "" && res.StatusCode == http.StatusOK {
		etag, length = res.Header.Get("ETag"), res.Header.Get("Content-Length")
	}
	digest := strings.Trim(strings.TrimPrefix(etag, "W/"), `"`)
	size, err := strconv.ParseInt(length, 10, 64)
	if err != nil || size < 0 || !digestOf.MatchString(digest) {
		return blobInfo{}, fmt.Errorf("huggingface: the upstream names no digest and size: %q, %q", etag, length)
	}
	return blobInfo{digest, size}, nil
}

func (h *handler) fileURL(c commit, path string) string {
	return h.d.Config.Mirror.HuggingFaceUpstream + "/" + c.model + "/resolve/" + c.id + "/" + escape(path)
}
