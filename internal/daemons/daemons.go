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
// The Java service during the migration: a GET or HEAD that misses here is
// relayed from the Java service and the binary is stored with the publish
// time the Java service recorded. A PUT of a version that only the Java
// service holds answers 409.
//
// For the GC and the explorer: List, Names, Versions, Has, Find and Delete;
// NamesWithUpstream and VersionsWithUpstream add what only the Java service
// holds. For the backfill: Copy.
package daemons

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
)

// Mount is the family's path prefix. The family routes everything below it
// itself, as the Java service does with its own route table: the catch-all
// 404 and the 405 for DELETE are this package's to answer.
const Mount = "/artifacts/daemons"

// Repository is the one repository of this wire: the path has no repository
// segment.
const Repository = "daemons"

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
		h.fail(w, "finding the daemon repository", err)
	}
	return false
}

// fail logs err and answers the family's 500.
func (h *handler) fail(w http.ResponseWriter, what string, err error) {
	h.d.Log.Error(what+" failed", "error", err)
	httpkit.Text(w, http.StatusInternalServerError, "internal daemon repository error")
}

// upstreamFailure answers a failed call to the Java service in plain text.
// A miss is the caller's own 404, so it is not handled here.
func upstreamFailure(w http.ResponseWriter, err error) {
	var status *upstream.StatusError
	if errors.As(err, &status) && (status.Status == http.StatusUnauthorized || status.Status == http.StatusForbidden) {
		httpkit.Text(w, status.Status, "the Java artifact service refused the credential")
		return
	}
	httpkit.Text(w, http.StatusBadGateway, "the Java artifact service could not answer this request")
}

func (h *handler) serve(w http.ResponseWriter, r *http.Request, name, version string) {
	d, ctx := h.d, r.Context()
	if !h.repository(w, r) {
		return
	}
	row, err := store.New(d.DB).DaemonsGetBinary(ctx, store.DaemonsGetBinaryParams{Repository: Repository, Name: name, Version: version})
	if errors.Is(err, pgx.ErrNoRows) {
		h.relay(w, r, name, version)
		return
	}
	if err != nil {
		h.fail(w, "reading a daemon binary's row", err)
		return
	}
	f, _, err := d.Volume.OpenFile(row.Path)
	if errors.Is(err, blobfs.ErrNotFound) {
		httpkit.Text(w, http.StatusNotFound, "the bytes of "+name+" "+version+" are not stored")
		return
	}
	if err != nil {
		h.fail(w, "opening a daemon binary", err)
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
	w.Header().Set("Cache-Control", cacheForever)
	_ = httpkit.SendFile(w, r, http.StatusOK, f, row.SizeBytes, d.Config.DownloadStallTimeout)
}

// relay serves a local miss from the Java service and keeps what was served.
// This is the one place the read path calls the upstream.
func (h *handler) relay(w http.ResponseWriter, r *http.Request, name, version string) {
	d := h.d
	err := d.Upstream.Relay(w, r, r.URL.EscapedPath(), blobfs.WriteOptions{MaxBytes: d.Config.Limits.Daemon}, nil,
		func(got *upstream.Fetched) error {
			// The client has its bytes; keep the copy even if it hangs up now.
			ctx, cancel := upstream.Keeping(r)
			defer cancel()
			_, err := keep(ctx, d, upstream.CallerOf(r), name, version, got)
			return err
		})
	switch {
	case err == nil, errors.Is(err, upstream.ErrServed):
	case errors.Is(err, upstream.ErrOff), errors.Is(err, upstream.ErrNotFound):
		httpkit.Text(w, http.StatusNotFound, "no such daemon binary: "+name+" version "+version)
	default:
		d.Log.Warn("relaying a daemon binary failed", "error", err)
		upstreamFailure(w, err)
	}
}

// Copy copies one version from the Java service into this store, with the
// publish time the Java service recorded. It is for the backfill; a read
// does the same on a miss. who must be allowed to read the Java explorer
// (admin, agent, system, ci-run): the publish time comes from there.
//
// copied is false and bytes is 0 when the version is stored here already.
// bytes is what this call fetched from the Java service. The Java service
// does not have it: an error that wraps upstream.ErrNotFound. Upstream off:
// upstream.ErrOff. On an error nothing is stored.
func Copy(ctx context.Context, d *app.Deps, who upstream.Caller, name, version string) (copied bool, bytes int64, err error) {
	path := Mount + "/" + name + "/" + version
	if !binaryPath.MatchString(path) {
		return false, 0, fmt.Errorf("daemons: %q %q is not a daemon name and version", name, version)
	}
	if ok, err := Has(ctx, d.DB, Repository, name, version); err != nil || ok {
		return false, 0, err
	}
	got, err := d.Upstream.Fetch(ctx, who, path, blobfs.WriteOptions{MaxBytes: d.Config.Limits.Daemon})
	if err != nil {
		if errors.Is(err, upstream.ErrNotFound) {
			err = fmt.Errorf("daemons: %s version %s: %w", name, version, err)
		}
		return false, 0, err
	}
	defer got.Temp.Discard()
	size := got.Temp.Size()
	outcome, err := keep(ctx, d, who, name, version, got)
	// Not Created: another writer stored this version first.
	return err == nil && outcome == files.Created, size, err
}

// keep stores a binary that was copied from the Java service. The relay of
// a read and Copy both end here.
//
// It first reads the version's publish time from the Java explorer. Without
// that time nothing is stored: "latest" is the version with the newest
// publish time, so a copy stamped "now" would become the latest version. The
// reader already has its bytes; the next reader that may read the explorer
// (admin, agent, system, ci-run) stores the binary.
func keep(ctx context.Context, d *app.Deps, who upstream.Caller, name, version string, got *upstream.Fetched) (files.Outcome, error) {
	listed, err := javaVersions(ctx, d, who, Repository, name)
	if err != nil {
		return 0, fmt.Errorf("daemons: the publish time of %s %s is not known: %w", name, version, err)
	}
	for _, v := range listed {
		if v.Version != version {
			continue
		}
		if v.Digest != "sha256:"+got.Temp.SHA256() {
			return 0, fmt.Errorf("daemons: %s %s: %w: the Java service lists %s, the copied bytes are sha256:%s", name, version, upstream.ErrBroken, v.Digest, got.Temp.SHA256())
		}
		publishedAt, err := time.Parse(time.RFC3339Nano, v.PublishedAt)
		if err != nil {
			return 0, fmt.Errorf("daemons: %s %s: %w: publishedAt %q", name, version, upstream.ErrBroken, v.PublishedAt)
		}
		outcome, _, err := storeBinary(ctx, d, got.Temp, name, version, publishedAt, files.SourceUpstream, "")
		return outcome, err
	}
	return 0, fmt.Errorf("daemons: %w: the Java explorer does not list %s %s", upstream.ErrBroken, name, version)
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

func (h *handler) publish(w http.ResponseWriter, r *http.Request, name, version string) {
	d, ctx := h.d, r.Context()
	if !h.repository(w, r) {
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
		h.fail(w, "reading a daemon binary's row", err)
		return
	}
	// A version that only the Java service holds counts as published. An
	// error is "cannot tell": refuse, do not publish over it.
	there, header, err := d.Upstream.Exists(ctx, upstream.CallerOf(r), r.URL.EscapedPath())
	if err != nil {
		d.Log.Warn("asking the Java service for a daemon binary failed", "error", err)
		upstreamFailure(w, err)
		return
	}
	if there {
		conflict(strings.TrimPrefix(header.Get("Docker-Content-Digest"), "sha256:"))
		return
	}
	publishedAt := d.Clock().UTC().Truncate(time.Microsecond)
	sha, size := temp.SHA256(), temp.Size()
	outcome, row, err := storeBinary(ctx, d, temp, name, version, publishedAt, files.SourcePublish, ingress.Publisher(ctx).Subject)
	switch {
	case err != nil:
		h.fail(w, "publishing a daemon binary", err)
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
