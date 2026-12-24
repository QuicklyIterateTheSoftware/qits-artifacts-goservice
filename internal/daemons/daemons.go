// Package daemons is the daemon binaries: /artifacts/daemons/<name>/<version>
// (java-surface.md, 15.3).
//
// The wire: PUT publishes one binary (a CI run only; the publish guard checks
// that before the route), GET and HEAD serve it. There is no os/arch segment,
// no "latest" and no list route. DELETE answers 405; everything else 404, in
// plain text, because bootstrap scripts pipe the answer into a file.
//
// The volume: daemons/<repository>/<name>/<version>, one file per version.
// The repository is always the seeded row "daemons". Each file has its
// stored_file row and a daemons_binary row with the name, the version and
// the publish time.
//
// A version never changes: a second PUT answers 409, also for the same bytes.
//
// A name belongs to the repository that released its newest version
// (releaseorigin.OwnerOf); a PUT of another repository's release answers 403
// (qits-5191).
//
// Binaries with source 'upstream' were copied from the retired Java
// service. They answer like any other binary.
//
// For the GC and the explorer: List, Names, Versions, Has, Find and Delete.
package daemons

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/ingress"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/releaseorigin"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

// Mount is the family's path prefix. The family routes everything below it
// itself, as the Java service does with its own route table: the catch-all
// 404 and the 405 for DELETE are this package's to answer.
const Mount = "/artifacts/daemons"

// Repository is the one repository of this wire: the path has no repository
// segment.
const Repository = "daemons"

// packageType is what a release calls a daemon (release_origin).
const packageType = "daemon"

const cacheForever = "public, max-age=31536000, immutable"

// binaryPath is the Java grammar: BASE/NAME/VERSION, no percent-encoded forms.
var binaryPath = regexp.MustCompile(`^` + Mount + `/([a-z0-9][a-z0-9._-]{0,63})/([A-Za-z0-9][A-Za-z0-9._+-]{0,127})$`)

// Family is this package's entry in internal/families.
func Family() app.Family { return app.Family{Name: "daemons", Register: Register} }

// Register registers the mount. Reads need no role: the gate has already
// asked for a valid credential.
func Register(mux app.Mux, d *app.Deps) {
	// Only a CI run publishes here. The guard refuses everyone else before
	// the route, in this family's body shape (Refuse).
	d.Guard.Claim(ingress.Surface{Prefix: Mount + "/", Methods: []string{http.MethodPut}, Refuse: Refuse})
	d.CountWith(repositories.DaemonBinaries.Key, func(ctx context.Context, repository string) (int64, int64, error) {
		row, err := store.New(d.DB).DaemonsCount(ctx, repository)
		return row.Items, row.Bytes, err
	})
	h := &handler{d}
	mux.Handle(Mount, h)
	mux.Handle(Mount+"/", h)
}

// Refuse is the body of a refused publish on this surface: plain text, the
// sentence and a newline.
var Refuse ingress.Refusal = ingress.RefusePlain

type handler struct{ d *app.Deps }

// ServeHTTP is the route table. The path is matched as the client sent it.
func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.EscapedPath()
	if m := binaryPath.FindStringSubmatch(path); m != nil {
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			h.serve(w, r, m[1], m[2])
			return
		case http.MethodPut:
			h.publish(w, r, m[1], m[2])
			return
		}
	}
	if r.Method == http.MethodDelete && strings.HasPrefix(path, Mount+"/") {
		httpkit.Text(w, http.StatusMethodNotAllowed, "this daemon repository does not implement delete")
		return
	}
	httpkit.Text(w, http.StatusNotFound, "not a route this daemon repository serves: "+path)
}

// repository checks the seeded row. A database error is a 500, never a 404.
func (h *handler) repository(w http.ResponseWriter, r *http.Request) bool {
	_, err := repositories.Find(r.Context(), h.d.DB, Repository, repositories.DaemonBinaries)
	switch {
	case err == nil:
		return true
	case errors.Is(err, repositories.ErrNotFound), errors.Is(err, repositories.ErrWrongType):
		httpkit.Text(w, http.StatusNotFound, "no such daemon repository '"+Repository+
			`'; create it with PUT /artifacts/api/repositories/`+Repository+` {"type":"daemon-binaries"}`)
	default:
		h.fail(w, r, "finding the daemon repository", err)
	}
	return false
}

// fail logs err and answers the family's 500.
func (h *handler) fail(w http.ResponseWriter, r *http.Request, what string, err error) {
	h.d.LogFailure(r, what+" failed", err)
	httpkit.Text(w, http.StatusInternalServerError, "internal daemon repository error")
}

func (h *handler) serve(w http.ResponseWriter, r *http.Request, name, version string) {
	h.serveWith(w, r, name, version, cacheForever, "")
}

// serveWith is serve with the Cache-Control and, when not empty, the
// Content-Disposition of the answer (the public route sets both).
func (h *handler) serveWith(w http.ResponseWriter, r *http.Request, name, version, cache, disposition string) {
	d, ctx := h.d, r.Context()
	if !h.repository(w, r) {
		return
	}
	row, err := store.New(d.DB).DaemonsGetBinary(ctx, store.DaemonsGetBinaryParams{Repository: Repository, Name: name, Version: version})
	if errors.Is(err, pgx.ErrNoRows) {
		httpkit.Text(w, http.StatusNotFound, "no such daemon binary: "+name+" version "+version)
		return
	}
	if err != nil {
		h.fail(w, r, "reading a daemon binary's row", err)
		return
	}
	f, _, err := d.Volume.OpenFile(row.Path)
	if errors.Is(err, blobfs.ErrNotFound) {
		httpkit.Text(w, http.StatusNotFound, "the bytes of "+name+" "+version+" are not stored")
		return
	}
	if err != nil {
		h.fail(w, r, "opening a daemon binary", err)
		return
	}
	defer f.Close()
	// HEAD counts as a read too. The GC reads this time.
	if err := store.New(d.DB).DaemonsTouchBinary(ctx, store.DaemonsTouchBinaryParams{
		Repository: Repository, Name: name, Version: version, Now: stamp(d.Clock()),
	}); err != nil {
		d.Log.Warn("touching a daemon binary failed", "error", err)
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("ETag", `"`+row.Sha256+`"`)
	w.Header().Set("Docker-Content-Digest", "sha256:"+row.Sha256)
	w.Header().Set("Cache-Control", cache)
	if disposition != "" {
		w.Header().Set("Content-Disposition", disposition)
	}
	_ = httpkit.SendFile(w, r, http.StatusOK, f, row.SizeBytes, d.Config.DownloadStallTimeout)
}

// storeBinary writes the file, its stored_file row and the daemons_binary
// row in one step. The first writer of a version wins: the outcome says so.
func storeBinary(ctx context.Context, d *app.Deps, temp *blobfs.Temp, name, version string, publishedAt time.Time, source, publisher string) (files.Outcome, store.StoredFile, error) {
	path, err := repositories.Path(repositories.DaemonBinaries, Repository, name, version)
	if err != nil {
		temp.Discard()
		return 0, store.StoredFile{}, err
	}
	sha, size := temp.SHA256(), temp.Size()
	return d.Files.Publish(ctx, temp, files.New{
		Path: path, Repository: Repository, ContentType: "application/octet-stream", PublishedBy: publisher, Source: source,
	}, func(q *store.Queries) error {
		return q.DaemonsInsertBinary(ctx, store.DaemonsInsertBinaryParams{
			Repository: Repository, Name: name, Version: version, Path: path, Sha256: sha, SizeBytes: size,
			PublishedAt: stamp(publishedAt), Source: source,
		})
	})
}

// mayPublish refuses a release of another repository than the name's owner. It
// guards against a mistake in a release.yml. A token that names no repository
// passes with a warning: the bootstrap's, and one of a qits-idp that does not
// take the claim (qits-release then asks for a token without it).
func (h *handler) mayPublish(w http.ResponseWriter, r *http.Request, name string) bool {
	owner, owned, err := releaseorigin.OwnerOf(r.Context(), h.d.DB, packageType, name)
	if err != nil {
		h.fail(w, r, "reading who releases a daemon", err)
		return false
	}
	if !owned {
		return true
	}
	repository := ingress.PublisherRepository(r.Context())
	if repository == "" {
		h.d.Log.Warn("a daemon is published by a token that names no repository", "daemon", name, "owner", owner.Repository)
		return true
	}
	if strings.EqualFold(repository, owner.ID) {
		return true
	}
	by := owner.Repository
	if owner.Project != "" {
		by = owner.Project + "/" + by
	}
	h.d.Log.Warn("refused a daemon of another repository", "daemon", name, "owner", by, "ownerId", owner.ID, "repositoryId", repository)
	httpkit.Text(w, http.StatusForbidden, "the daemon name '"+name+"' belongs to the repository "+by+
		", which released its newest version; publish under another name, or archive that repository to hand the name over")
	return false
}

func (h *handler) publish(w http.ResponseWriter, r *http.Request, name, version string) {
	d, ctx := h.d, r.Context()
	if !h.repository(w, r) {
		return
	}
	if !h.mayPublish(w, r, name) {
		return
	}
	limit := d.Config.Limits.Daemon
	temp, err := d.Volume.Stage(ctx, httpkit.Upload(w, r, d.Config.UploadIdleTimeout), blobfs.WriteOptions{MaxBytes: limit})
	var tooLarge *blobfs.TooLargeError
	switch {
	case err == nil:
	case httpkit.UploadFailure(w, err): // the bare 413 of the global ceiling
		return
	case errors.As(err, &tooLarge):
		httpkit.Text(w, http.StatusRequestEntityTooLarge, httpkit.CapMessage(tooLarge.Limit))
		return
	default:
		httpkit.Text(w, http.StatusBadRequest, "the upload stream failed: "+err.Error())
		return
	}
	defer temp.Discard()
	if temp.Size() == 0 {
		httpkit.Text(w, http.StatusBadRequest, "an empty body is not a daemon binary")
		return
	}
	conflict := func(sha string) {
		httpkit.Text(w, http.StatusConflict, "version "+version+" of "+name+" is already published (sha256:"+sha+
			"); daemon versions are immutable — publish a new version")
	}
	q := store.New(d.DB)
	key := store.DaemonsGetBinaryParams{Repository: Repository, Name: name, Version: version}
	existing, err := q.DaemonsGetBinary(ctx, key)
	switch {
	case err == nil:
		conflict(existing.Sha256)
		return
	case !errors.Is(err, pgx.ErrNoRows):
		h.fail(w, r, "reading a daemon binary's row", err)
		return
	}
	publishedAt := d.Clock().UTC().Truncate(time.Microsecond)
	sha, size := temp.SHA256(), temp.Size()
	outcome, row, err := storeBinary(ctx, d, temp, name, version, publishedAt, files.SourcePublish, ingress.Publisher(ctx).Subject)
	switch {
	case err != nil:
		h.fail(w, r, "publishing a daemon binary", err)
	case outcome != files.Created:
		// Another writer won this version between the check and the insert.
		conflict(row.Sha256)
	default:
		writeJSON(w, http.StatusCreated, []field{
			{"name", name}, {"version", version}, {"digest", "sha256:" + sha}, {"sizeBytes", size},
			{"publishedAt", httpkit.Instant(publishedAt)},
		})
	}
}

func stamp(t time.Time) pgtype.Timestamptz {
	return pgtype.Timestamptz{Time: t.UTC().Truncate(time.Microsecond), Valid: true}
}

// field is one key of a JSON answer. A list of them keeps the key order of
// the Java service.
type field struct {
	key   string
	value any
}

// writeJSON writes the object as the Java wire routes do: compact, keys in
// the given order, "<" and "&" not escaped, no trailing newline.
func writeJSON(w http.ResponseWriter, status int, fields []field) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	for i, f := range fields {
		if i > 0 {
			buf.WriteByte(',')
		}
		_ = enc.Encode(f.key)
		buf.Truncate(buf.Len() - 1) // the encoder's newline
		buf.WriteByte(':')
		_ = enc.Encode(f.value)
		buf.Truncate(buf.Len() - 1)
	}
	buf.WriteByte('}')
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(buf.Len()))
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}
