package pypi

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/fill"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

const (
	jsonType = "application/vnd.pypi.simple.v1+json"

	// indexTimeout bounds one fetch of a project page. With a stored page
	// to fall back on it is shorter: pip waits 15 s for an answer.
	indexTimeout      = 30 * time.Second
	revalidateTimeout = 10 * time.Second
	// storeTimeout bounds the database work of one page.
	storeTimeout = time.Minute

	fileBatch = 1000
)

// indexFile is one file of a project page (PEP 691). A field that is not here
// does not reach the client: provenance names a URL on the internet.
type indexFile struct {
	Filename       string            `json:"filename"`
	URL            string            `json:"url"`
	Hashes         map[string]string `json:"hashes"`
	RequiresPython string            `json:"requires-python,omitempty"`
	Size           *int64            `json:"size,omitempty"`
	UploadTime     string            `json:"upload-time,omitempty"`
	// Yanked is a boolean, or the reason.
	Yanked any `json:"yanked"`
	// CoreMetadata is a boolean, or the hashes of the .metadata file.
	CoreMetadata any `json:"core-metadata,omitempty"`
}

func (f indexFile) metadataSHA256() string {
	hashes, _ := f.CoreMetadata.(map[string]any)
	sha, _ := hashes["sha256"].(string)
	return sha
}

// clean reduces f to what this cache can serve: its URL becomes relative to
// the project page. Not ok: the file has no sha256, or is not where the files
// of filesUpstream are.
func (f *indexFile) clean(filesUpstream string) (ok bool) {
	raw, below := strings.CutPrefix(f.URL, filesUpstream+"/")
	rel, err := url.PathUnescape(raw)
	sha := f.Hashes["sha256"]
	if !below || err != nil || !filePath.MatchString(rel) || !strings.HasSuffix(rel, "/"+f.Filename) ||
		strings.HasSuffix(rel, metadataSuffix) || !sha256Of.MatchString(sha) {
		return false
	}
	f.URL = "../../files/" + rel
	f.Hashes = map[string]string{"sha256": sha}
	if f.Size != nil && *f.Size < 0 {
		f.Size = nil
	}
	if _, reason := f.Yanked.(string); !reason {
		f.Yanked = f.Yanked == true
	}
	// Without a hash the .metadata cannot be checked, so it is not offered.
	if m := f.metadataSHA256(); sha256Of.MatchString(m) {
		f.CoreMetadata = map[string]string{"sha256": m}
	} else {
		f.CoreMetadata = nil
	}
	return true
}

// readIndex reads a project page, the upstream's or a stored one, file by
// file, so that it is never in memory as a whole.
func readIndex(r io.Reader, file func(indexFile) error) (versions []string, err error) {
	dec := json.NewDecoder(r)
	expect := func(want json.Delim) error {
		if t, err := dec.Token(); err != nil {
			return err
		} else if t != want {
			return fmt.Errorf("pypi: not a project page: %v instead of %v", t, want)
		}
		return nil
	}
	if err := expect('{'); err != nil {
		return nil, err
	}
	found := false
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return nil, err
		}
		switch key {
		case "files":
			if found {
				return nil, errors.New("pypi: not a project page: two lists of files")
			}
			found = true
			if err := expect('['); err != nil {
				return nil, err
			}
			for dec.More() {
				var f indexFile
				if err := dec.Decode(&f); err != nil {
					return nil, err
				}
				if err := file(f); err != nil {
					return nil, err
				}
			}
			err = expect(']')
		case "versions":
			err = dec.Decode(&versions)
		default:
			var skipped json.RawMessage
			err = dec.Decode(&skipped)
		}
		if err != nil {
			return nil, err
		}
	}
	if err := expect('}'); err != nil {
		return nil, err
	}
	if !found {
		return nil, errors.New("pypi: not a project page: no files")
	}
	return versions, nil
}

// index is a project page as pypi_index holds it.
type index struct {
	body   []byte
	origin fill.Origin
}

// stale is for a page the upstream could not renew.
const stale fill.Origin = "stale"

func (h *handler) simple(w http.ResponseWriter, r *http.Request, repository, project string, directory bool) error {
	canonical := normalize(project)
	if canonical != project || !directory {
		// Relative, for a proxy that adds a prefix. http.Redirect would make
		// it absolute.
		to := canonical + "/"
		if directory {
			to = "../" + to
		}
		w.Header().Set("Location", to)
		w.WriteHeader(http.StatusMovedPermanently)
		return nil
	}
	idx, err := h.index(r.Context(), repository, project)
	if err != nil {
		return err
	}
	h.answered(repository, "simple/"+project+"/", idx.origin)
	asJSON := acceptsJSON(r)
	contentType := "text/html; charset=utf-8"
	if asJSON {
		contentType = jsonType
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Vary", "Accept")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return nil
	}
	doc, err := gzip.NewReader(bytes.NewReader(idx.body))
	if err == nil {
		if asJSON {
			_, err = io.Copy(w, doc)
		} else {
			err = writeHTML(w, project, doc)
		}
	}
	if err != nil {
		h.d.LogFailure(r, "pypi: a project page was cut", err)
		// The status is out. Cut the connection, or half a page looks whole.
		panic(http.ErrAbortHandler)
	}
	return nil
}

// acceptsJSON: the client names the JSON form. Any other, also */*, gets HTML,
// as from PyPI.
func acceptsJSON(r *http.Request) bool {
	for _, accept := range r.Header.Values("Accept") {
		for part := range strings.SplitSeq(accept, ",") {
			t, params, err := mime.ParseMediaType(part)
			if err == nil && (t == jsonType || t == "application/vnd.pypi.simple.latest+json") {
				refused := params["q"] != "" && strings.Trim(params["q"], "0.") == ""
				return !refused
			}
		}
	}
	return false
}

func writeHTML(w io.Writer, project string, doc io.Reader) error {
	out := bufio.NewWriter(w)
	fmt.Fprintf(out, "<!DOCTYPE html>\n<html>\n<head><meta name=\"pypi:repository-version\" content=\"1.1\"><title>Links for %[1]s</title></head>\n<body>\n<h1>Links for %[1]s</h1>\n", project)
	attribute := func(name, value string) {
		if value != "" {
			fmt.Fprintf(out, ` %s="%s"`, name, html.EscapeString(value))
		}
	}
	_, err := readIndex(doc, func(f indexFile) error {
		out.WriteString("<a")
		attribute("href", f.URL+"#sha256="+f.Hashes["sha256"])
		attribute("data-requires-python", f.RequiresPython)
		if sha := f.metadataSHA256(); sha != "" {
			attribute("data-core-metadata", "sha256="+sha)
		}
		if f.Yanked == true {
			out.WriteString(` data-yanked=""`)
		} else if reason, ok := f.Yanked.(string); ok {
			attribute("data-yanked", reason)
		}
		_, err := fmt.Fprintf(out, ">%s</a><br>\n", html.EscapeString(f.Filename))
		return err
	})
	if err != nil {
		return err
	}
	out.WriteString("</body>\n</html>\n")
	return out.Flush()
}

// index returns the project page from the store or the upstream. Requests
// for one page at the same time share the work and the bytes. It goes on when
// a client leaves.
func (h *handler) index(ctx context.Context, repository, project string) (index, error) {
	started := false
	done := h.indexes.DoChan(repository+"/"+project, func() (any, error) {
		started = true
		return h.load(repository, project)
	})
	select {
	case <-ctx.Done():
		return index{}, ctx.Err()
	case res := <-done:
		idx, _ := res.Val.(index)
		if !started && idx.origin == fill.Fill {
			idx.origin = fill.Join
		}
		return idx, res.Err
	}
}

func (h *handler) load(repository, project string) (index, error) {
	ctx, cancel := context.WithTimeout(context.Background(), indexTimeout+storeTimeout)
	defer cancel()
	cached, err := h.d.Queries().PypiGetIndex(ctx, store.PypiGetIndexParams{Repository: repository, Project: project})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return index{}, err
	}
	isCached := err == nil
	if isCached && h.d.Clock().Sub(cached.FetchedAt.Time) <= h.d.Config.Mirror.PyPIIndexTTL {
		return index{cached.Body, fill.Hit}, nil
	}
	timeout, etag := indexTimeout, ""
	if isCached {
		timeout = revalidateTimeout
		if cached.Etag != nil {
			etag = *cached.Etag
		}
	}
	body, err := h.fetch(ctx, repository, project, etag, timeout)
	switch {
	case err == nil && body == nil:
		return index{cached.Body, fill.Hit}, nil
	case err == nil:
		return index{body, fill.Fill}, nil
	case isCached && !errors.Is(err, errNotFound):
		h.d.Log.Warn("pypi: a project page could not be renewed; the stored one is served", "repository", repository, "project", project, "error", err)
		return index{cached.Body, stale}, nil
	}
	return index{}, err
}

// fetch asks the upstream for a project page and stores it. A nil body: the
// page with this etag is still the current one.
func (h *handler) fetch(ctx context.Context, repository, project, etag string, timeout time.Duration) ([]byte, error) {
	body, newEtag, err := h.download(ctx, project, etag, timeout)
	if err != nil {
		return nil, err
	}
	q, now := h.d.Queries(), pgtype.Timestamptz{Time: h.d.Clock(), Valid: true}
	if body == nil {
		return nil, q.PypiTouchIndex(ctx, store.PypiTouchIndexParams{Repository: repository, Project: project, FetchedAt: now})
	}

	tx, err := h.d.DB.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	q = store.New(tx)
	if err := q.PypiUpsertIndex(ctx, store.PypiUpsertIndexParams{Repository: repository, Project: project, Body: body, Etag: newEtag, FetchedAt: now}); err != nil {
		return nil, err
	}
	if err := storeFiles(ctx, q, repository, project, body); err != nil {
		return nil, err
	}
	return body, tx.Commit(ctx)
}

// download reads the upstream's page and packs what clean leaves of it.
func (h *handler) download(ctx context.Context, project, etag string, timeout time.Duration) (body []byte, newEtag *string, err error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	select {
	case h.slots <- struct{}{}:
		defer func() { <-h.slots }()
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
	header := http.Header{"Accept": {jsonType}}
	if etag != "" {
		header.Set("If-None-Match", etag)
	}
	res, err := h.upstream.Do(ctx, http.MethodGet, h.d.Config.Mirror.PyPIUpstream+"/"+project+"/", header)
	if err != nil {
		return nil, nil, err
	}
	defer res.Body.Close()
	switch {
	case res.StatusCode == http.StatusOK:
	case res.StatusCode == http.StatusNotModified && etag != "":
		return nil, nil, nil
	case res.StatusCode == http.StatusNotFound:
		return nil, nil, errNotFound
	default:
		return nil, nil, fmt.Errorf("pypi: the upstream answered %d", res.StatusCode)
	}

	var packed bytes.Buffer
	zip := gzip.NewWriter(&packed)
	enc := json.NewEncoder(zip)
	enc.SetEscapeHTML(false)
	fmt.Fprintf(zip, `{"meta":{"api-version":"1.1"},"name":%q,"files":[`, project)
	comma, refused := "", 0
	versions, err := readIndex(http.MaxBytesReader(nil, res.Body, h.d.Config.Limits.PyPIIndex), func(f indexFile) error {
		if !f.clean(h.d.Config.Mirror.PyPIFilesUpstream) {
			refused++
			return nil
		}
		io.WriteString(zip, comma)
		comma = ","
		return enc.Encode(f)
	})
	if err != nil {
		return nil, nil, err
	}
	if refused > 0 {
		h.d.Log.Warn("pypi: files were left out of a project page: no sha256, or not a file of the upstream", "project", project, "files", refused)
	}
	if versions == nil {
		versions = []string{}
	}
	io.WriteString(zip, `],"versions":`)
	if err := enc.Encode(versions); err != nil {
		return nil, nil, err
	}
	io.WriteString(zip, "}")
	if err := zip.Close(); err != nil {
		return nil, nil, err
	}
	if v := res.Header.Get("ETag"); v != "" {
		newEtag = &v
	}
	return packed.Bytes(), newEtag, nil
}

// storeFiles writes the pypi_file rows of a packed page.
func storeFiles(ctx context.Context, q *store.Queries, repository, project string, body []byte) error {
	doc, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		return err
	}
	batch := store.PypiUpsertFilesParams{Repository: repository, Project: project}
	flush := func() error {
		if len(batch.Paths) == 0 {
			return nil
		}
		err := q.PypiUpsertFiles(ctx, batch)
		batch.Paths, batch.Sha256s, batch.MetadataSha256s, batch.Sizes = nil, nil, nil, nil
		return err
	}
	_, err = readIndex(doc, func(f indexFile) error {
		path, err := volumePath(repository, strings.TrimPrefix(f.URL, "../../files/"))
		if err != nil {
			return err
		}
		size := int64(fill.UnknownSize)
		if f.Size != nil {
			size = *f.Size
		}
		batch.Paths = append(batch.Paths, path)
		batch.Sha256s = append(batch.Sha256s, f.Hashes["sha256"])
		batch.MetadataSha256s = append(batch.MetadataSha256s, f.metadataSHA256())
		batch.Sizes = append(batch.Sizes, size)
		if len(batch.Paths) == fileBatch {
			return flush()
		}
		return nil
	})
	if err != nil {
		return err
	}
	return flush()
}
