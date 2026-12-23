// Package huggingface is the pull-through cache of Hugging Face models
// (qits-4723), for huggingface_hub:
//
//	/artifacts/huggingface/<repository>/api/models/<ns>/<name>                          the model's info, at main
//	/artifacts/huggingface/<repository>/api/models/<ns>/<name>/revision/<rev>           its info
//	/artifacts/huggingface/<repository>/api/models/<ns>/<name>/tree/<rev>[/<path>]      its files, in pages
//	/artifacts/huggingface/<repository>/<ns>/<name>/resolve/<rev>/<path>                a file
//
// GET and HEAD only, and only models: no datasets, no spaces, no search.
// HF_ENDPOINT for the client is .../artifacts/huggingface/hf.
//
// # Revisions
//
// Everything is stored by the commit it belongs to and stays until it is
// evicted. A branch or a tag is asked for again after HuggingFaceRefTTL; when
// the upstream fails, the last commit it pointed at is served. A 404 is an
// answer, not a failure. A slash in a revision comes encoded (refs%2Fpr%2F1).
//
// # Files
//
// The upstream names a big file (LFS) by its sha256 and a small one by its git
// blob id. A file is on the volume below that digest:
//
//	huggingface/<repository>/blobs/<first two>/<digest>
//
// So a stored file is certain to be the right one, also a small one, whose
// sha256 nobody tells: only bytes with that digest get there. It is streamed
// while it is stored (internal/fill), and the client never sees a redirect.
//
// This is no open proxy: it asks HuggingFaceUpstream, and what that redirects
// to on HuggingFaceRedirectHosts. No header of the client goes there.
//
// Xet, a protocol with its own servers, is hidden from the client: xetHash is
// taken out of the documents, and no X-Xet header is sent.
//
// Files go by last access, what is known of a commit when none of its files
// is left. The pinned models stay (internal/mirror).
package huggingface

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"regexp"
	"strings"
	"unicode"

	"golang.org/x/sync/singleflight"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/fill"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/proxyhttp"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

// Mount is the family's path prefix.
const Mount = "/artifacts/huggingface"

// fetches is how many documents and file headers are asked for at once.
const fetches = 8

// Family is this package's entry in internal/families.
func Family() app.Family { return app.Family{Name: "huggingface", Register: Register} }

// Register registers the mounts. Reads need no role: the gate has already
// asked for a valid credential.
func Register(mux app.Mux, d *app.Deps) {
	h := &handler{
		d:        d,
		upstream: proxyhttp.NewNoRedirectClient(),
		fills:    fill.New(d.Files, d.Log, fill.Options{}),
		slots:    make(chan struct{}, fetches),
	}
	d.AtStop(h.fills.Shutdown)
	mux.Handle(Mount, h)
	mux.Handle(Mount+"/", h)
}

type handler struct {
	d        *app.Deps
	upstream *proxyhttp.Client
	fills    *fill.Filler
	loads    singleflight.Group
	slots    chan struct{}
}

const (
	modelPattern  = `[A-Za-z0-9][A-Za-z0-9._-]{0,95}/[A-Za-z0-9][A-Za-z0-9._-]{0,95}`
	commitPattern = `[0-9a-f]{40}`
)

var (
	modelName    = regexp.MustCompile(`^` + modelPattern + `$`)
	commitID     = regexp.MustCompile(`^` + commitPattern + `$`)
	revisionName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/+-]{0,254}$`)
	pinned       = regexp.MustCompile(`^` + modelPattern + `@` + commitPattern + `$`)
)

// CheckPin checks one entry of config.Mirror.EvictionHuggingFacePins.
func CheckPin(pin string) error {
	if !pinned.MatchString(pin) {
		return fmt.Errorf("a Hugging Face pin is <namespace>/<name>@<commit>, got %q", pin)
	}
	return nil
}

// stale is for a branch or a tag the upstream could not renew.
const stale fill.Origin = "stale"

// refused is an answer the client gets as a 404: there is no such thing, or
// it is not public. code and message are the upstream's.
type refused struct{ code, message string }

func (e *refused) Error() string { return "huggingface: " + e.code + ": " + e.message }

var (
	errNotFound = &refused{message: "not found"}
	errBadQuery = errors.New("huggingface: bad query")
	errTooLarge = errors.New("huggingface: the file is over the limit of this cache")
)

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		httpkit.Close(w)
		httpkit.Text(w, http.StatusMethodNotAllowed, "this is a read-only cache of Hugging Face")
		return
	}
	if err := h.route(w, r); err != nil {
		h.fail(w, r, err)
	}
}

func (h *handler) route(w http.ResponseWriter, r *http.Request) error {
	seg := httpkit.Segments(r) // artifacts, huggingface, <repository>, ...
	if len(seg) < 7 || strings.HasSuffix(r.URL.Path, "/") {
		return errNotFound
	}
	repository, seg := seg[2], seg[3:]
	// A slash inside a segment came encoded. In a path it is one more slash.
	switch {
	case seg[0] == "api" && seg[1] == "models":
		model, rest := seg[2]+"/"+seg[3], seg[4:]
		switch {
		case len(rest) == 0:
			return h.info(w, r, repository, model, "main")
		case len(rest) == 2 && rest[0] == "revision":
			return h.info(w, r, repository, model, rest[1])
		case len(rest) >= 2 && rest[0] == "tree":
			return h.tree(w, r, repository, model, rest[1], strings.Join(rest[2:], "/"))
		}
	case len(seg) >= 5 && seg[2] == "resolve":
		return h.file(w, r, repository, seg[0]+"/"+seg[1], seg[3], strings.Join(seg[4:], "/"))
	}
	return errNotFound
}

// check looks at everything of a request that goes into an upstream URL.
// path may be empty.
func (h *handler) check(ctx context.Context, repository, model, revision, path string) error {
	if !modelName.MatchString(model) || strings.Contains(model, "..") ||
		!revisionName.MatchString(revision) || !fs.ValidPath(revision) ||
		path != "" && (len(path) > 1024 || path == "." || !fs.ValidPath(path) || strings.ContainsFunc(path, unicode.IsControl)) {
		return errNotFound
	}
	_, err := repositories.Find(ctx, h.d.DB, repository, repositories.HuggingFaceProxy)
	if errors.Is(err, repositories.ErrNotFound) || errors.Is(err, repositories.ErrWrongType) {
		return errNotFound
	}
	return err
}

func (h *handler) fail(w http.ResponseWriter, r *http.Request, err error) {
	answer := func(status int, code, message string) {
		if code != "" {
			w.Header().Set("X-Error-Code", code)
		}
		w.Header().Set("X-Error-Message", message)
		httpkit.Text(w, status, message)
	}
	var no *refused
	switch {
	case errors.As(err, &no):
		answer(http.StatusNotFound, no.code, no.message)
	case errors.Is(err, errBadQuery):
		answer(http.StatusBadRequest, "", "bad query")
	case errors.Is(err, errTooLarge):
		// No 5xx: the client would try again.
		answer(http.StatusRequestEntityTooLarge, "", "the file is over the size limit of this cache")
	case errors.Is(err, fill.ErrClosed):
		answer(http.StatusServiceUnavailable, "", "the service is stopping")
	default:
		h.d.LogFailure(r, "huggingface: a request failed", err)
		answer(http.StatusBadGateway, "", "the cache could not get this from Hugging Face")
	}
}

// answered writes the one line per answer that shows what came from the
// cache, and moves the access time of the commit.
func (h *handler) answered(r *http.Request, c commit, origin fill.Origin) {
	path := strings.TrimPrefix(r.URL.Path, Mount+"/"+c.repository+"/")
	h.d.Log.Info("huggingface: answered", "repository", c.repository, "path", path, "commit", c.id, "origin", string(origin))
	err := h.d.Queries().HfTouchCommit(r.Context(), store.HfTouchCommitParams{
		Repository: c.repository, Model: c.model, CommitID: c.id, Now: h.now(),
	})
	if err != nil {
		h.d.Log.Warn("huggingface: the access time was not written", "model", c.model, "commit", c.id, "error", err)
	}
}

// first is the origin to log for an answer from two parts: what the first
// one needed from the upstream, else that of the second.
func first(a, b fill.Origin) fill.Origin {
	if a != fill.Hit {
		return a
	}
	return b
}
