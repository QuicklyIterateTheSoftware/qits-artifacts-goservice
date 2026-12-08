// Package blobs is the generic blob store of the ci-* repositories
// (ci-screenshots, ci-videos, ci-baselines): upload, read and list under
// /artifacts/api/repositories/{repo}/blobs (java-surface.md, 14.1).
//
// # Layout
//
// A blob is one file per repository and content hash:
//
//	/data/blobs/<repository>/<first two hex digits>/<sha256>
//
// with one stored_file row. Every upload also writes one blobs_record row
// (media type, size, time, metadata): two uploads of the same bytes are two
// records of one file. There is no DELETE, Range, ETag or paging on the
// wire, as in the Java service.
//
// # The Java service during the migration
//
//   - GET and HEAD of a blob that is not here are relayed from the Java
//     service; a GET stores the file (stored_file.source = 'upstream'). No
//     record is made for it.
//   - While the upstream is on, the list is the Java service's list plus the
//     records uploaded here (source 'publish'). When the Java service does
//     not answer, the list answers 502: never half a list.
//   - Before the Java service is switched off, run ImportRecords for each
//     ci-* repository: it copies the Java records into blobs_record (source
//     'upstream'). With the upstream off the list shows every local record.
//     The bytes of an imported record still come by copy-on-read, so read
//     them before the switch-off too, or copy them with Import (one blob
//     per call, for a backfill).
//
// # For the GC and the explorer
//
// List, Count and Delete below. Count is also registered as the repository
// list's counter for the three CI types.
//
// # Known differences from the Java service
//
//   - Metadata keys are lower case (httpkit.MetaHeaders). Every required key
//     is lower case, so no known client is affected. A `meta.<key>` query
//     matches the stored key exactly.
//   - `existing` is true when a file with the same bytes is stored in any
//     repository outside /data/oci; the Java service also counts OCI blobs.
//   - qits:system may upload (it passes every role check, owner ruling
//     qits-3092); the Java service lets only qits:ci-run in.
//   - A metadata limit answers 400 with {"message": ...}; the Java body is
//     not pinned (most likely empty).
package blobs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

// Family is this package's entry in internal/families.
func Family() app.Family { return app.Family{Name: "blobs", Register: Register} }

// Register registers the routes. An upload is a CI run's; the PublishGuard
// does not cover /artifacts/api, so the role check is on the route.
func Register(mux app.Mux, d *app.Deps) {
	h := &handlers{d}
	mux.Handle("POST /artifacts/api/repositories/{repo}/blobs", d.Roles(app.RoleCIRun)(http.HandlerFunc(h.upload)))
	mux.Handle("GET /artifacts/api/repositories/{repo}/blobs", d.Read(http.HandlerFunc(h.list)))
	mux.Handle("GET /artifacts/api/repositories/{repo}/blobs/{id}", d.Read(http.HandlerFunc(h.read)))
	mux.Handle("HEAD /artifacts/api/repositories/{repo}/blobs/{id}", d.Read(http.HandlerFunc(h.read)))
	for key := range profiles {
		d.CountWith(key, func(ctx context.Context, repository string) (int64, int64, error) {
			return Count(ctx, d.DB, repository)
		})
	}
}

type handlers struct{ d *app.Deps }

// profile holds the upload rules of one repository type (14.1.8).
type profile struct {
	media    []string // sorted: the 400 names them in this order
	required []string
	maxBytes int64
}

const mib = 1 << 20

// profiles are the types that take uploads here, by stored key. Every other
// type takes none: its profile is the zero value.
var profiles = map[string]*profile{
	repositories.CIScreenshots.Key: {
		media: []string{"image/jpeg", "image/png", "image/svg+xml"},
		required: []string{"git.branch.name", "git.commit.hash", "qits.userflow.name", "qits.userflow.hash",
			"qits.display.name", "qits.diff.hash", "media.resolution.width", "media.resolution.height"},
		maxBytes: 25 * mib,
	},
	repositories.CIVideos.Key: {
		media: []string{"video/mp4", "video/webm"},
		required: []string{"git.branch.name", "git.commit.hash", "qits.userflow.name", "qits.userflow.hash",
			"qits.display.name", "qits.diff.hash", "media.resolution.length"},
		maxBytes: 64 * mib,
	},
	repositories.CIBaselines.Key: {
		media:    []string{"application/json", "font/woff2", "image/png", "text/html"},
		required: []string{"git.repository.name", "qits.path"},
		maxBytes: 64 * mib,
	},
}

func profileOf(typeKey string) *profile {
	if p := profiles[typeKey]; p != nil {
		return p
	}
	return &profile{}
}

func (p *profile) accepts(media string) bool {
	for _, m := range p.media {
		if m == media {
			return true
		}
	}
	return false
}

var blobID = regexp.MustCompile(`^[0-9a-f]{64}$`)

// pathOf is the blob's file on the volume.
func pathOf(repository, id string) (string, error) {
	return repositories.Path(repositories.CIBaselines, repository, id[:2], id)
}

// Source of a record.
const (
	SourcePublish  = "publish"  // uploaded to this service
	SourceUpstream = "upstream" // copied from the Java service's list
)

// Record is one upload.
type Record struct {
	// BlobID is the SHA-256 of the bytes: the id on the wire.
	BlobID     string
	Repository string
	MediaType  string
	SizeBytes  int64
	CreatedAt  time.Time
	// AccessedAt is nil when the blob was never read.
	AccessedAt *time.Time
	// Meta holds the publisher's keys and the server's "mediatype" and "created-at".
	Meta   map[string]string
	Source string
	// Path is the file on the volume and StoredAt when its bytes arrived
	// (the GC's grace clock). Both are zero when the bytes are not here: an
	// imported record whose blob was not read yet.
	Path     string
	StoredAt time.Time

	rowID string
}

// List returns every record of a repository, newest first.
func List(ctx context.Context, db store.DBTX, repository string) ([]Record, error) {
	rows, err := store.New(db).BlobsListRecords(ctx, repository)
	if err != nil {
		return nil, err
	}
	out := make([]Record, 0, len(rows))
	for _, row := range rows {
		rec := Record{
			BlobID: row.BlobID, Repository: row.Repository, MediaType: row.Mediatype, SizeBytes: row.SizeBytes,
			CreatedAt: row.CreatedAt.Time, Source: row.Source, Meta: map[string]string{}, rowID: row.ID,
		}
		if row.AccessedAt.Valid {
			t := row.AccessedAt.Time
			rec.AccessedAt = &t
		}
		if err := json.Unmarshal(row.Meta, &rec.Meta); err != nil {
			return nil, err
		}
		if row.FilePath != nil {
			rec.Path, rec.StoredAt = *row.FilePath, row.FileStoredAt.Time
		}
		out = append(out, rec)
	}
	return out, nil
}

// Count gives the figures of GET /artifacts/api/repositories for a CI
// repository: its records (the same bytes twice count twice) and the bytes
// of its distinct blobs.
func Count(ctx context.Context, db store.DBTX, repository string) (records, distinctBytes int64, err error) {
	row, err := store.New(db).BlobsCount(ctx, repository)
	return row.Records, row.DistinctBytes, err
}

// Delete removes a blob from a repository: its records, its stored_file row
// and its file, rows first. It reports whether anything was there. No wire
// route calls it; it is for the GC.
func Delete(ctx context.Context, d *app.Deps, repository, id string) (bool, error) {
	if !blobID.MatchString(id) {
		return false, nil
	}
	path, err := pathOf(repository, id)
	if err != nil {
		return false, nil
	}
	n, err := d.Queries().BlobsDeleteRecords(ctx, store.BlobsDeleteRecordsParams{Repository: repository, BlobID: id})
	if err != nil {
		return false, err
	}
	had, err := d.Files.Delete(ctx, path)
	return n > 0 || had, err
}

// findRepository returns the repository row of any type. ok is false after
// the answer was written: 404 for an unknown name, 500 for a database error
// (never a 404: a repository must not look gone during a database restart).
func (h *handlers) findRepository(w http.ResponseWriter, r *http.Request) (store.Repository, bool) {
	name := r.PathValue("repo")
	row, err := h.d.Queries().GetRepository(r.Context(), name)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		message(w, http.StatusNotFound, "No such artifacts repository: "+name)
		return row, false
	case err != nil:
		h.fail(w, "reading repository "+name, err)
		return row, false
	}
	return row, true
}

func (h *handlers) fail(w http.ResponseWriter, what string, err error) {
	h.d.Log.Error(what+" failed", "error", err)
	message(w, http.StatusInternalServerError, "Internal Server Error")
}

// registeredKeys is the sorted list in the unknown-type message.
func registeredKeys() string {
	keys := make([]string, 0, len(repositories.Types))
	for _, t := range repositories.Types {
		keys = append(keys, t.Key)
	}
	sort.Strings(keys)
	return "[" + strings.Join(keys, ", ") + "]"
}

// newRowID makes a time-ordered id in the UUIDv7 form: 48 bits of
// milliseconds, then random bits.
func newRowID(now time.Time) string {
	var b [16]byte
	ms := uint64(now.UnixMilli())
	for i := 0; i < 6; i++ {
		b[i] = byte(ms >> (8 * (5 - i)))
	}
	_, _ = rand.Read(b[6:])
	b[6] = b[6]&0x0f | 0x70
	b[8] = b[8]&0x3f | 0x80
	s := hex.EncodeToString(b[:])
	return s[:8] + "-" + s[8:12] + "-" + s[12:16] + "-" + s[16:20] + "-" + s[20:]
}

func timestamp(t time.Time) pgtype.Timestamptz {
	return pgtype.Timestamptz{Time: t, Valid: true}
}

// writeJSON writes v as the Java service's JSON: no HTML escaping, no
// trailing newline.
func writeJSON(w http.ResponseWriter, status int, v any) {
	var buf strings.Builder
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	body := strings.TrimSuffix(buf.String(), "\n")
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", itoa(len(body)))
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

// message writes the API's error body: {"message":"<text>"}.
func message(w http.ResponseWriter, status int, text string) {
	writeJSON(w, status, struct {
		Message string `json:"message"`
	}{text})
}
