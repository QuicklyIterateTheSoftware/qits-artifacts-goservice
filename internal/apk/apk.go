// Package apk is the Android package store: /artifacts/apk/<name>/<version>
// (qits-4176, epic qits-2397), modelled on internal/daemons.
//
// The wire: PUT publishes one signed APK (a CI run only; the publish guard
// checks that before the route), GET and HEAD serve it to the read roles.
// The publisher states two facts of the package in headers, and the store
// does not open the APK to check them:
//
//	X-Artifacts-Apk-Version-Code         the versionCode, a positive integer
//	X-Artifacts-Apk-Certificate-Sha256   the SHA-256 of the signing certificate:
//	                                64 hex characters, or 32 upper-case pairs
//	                                separated by colons (keytool's form)
//
// Both are required. The certificate digest is stored as 64 lower-case hex
// characters. There is no list route here: the explorer lists (listApks,
// listApkVersions). The newest version is served twice: to any signed-in
// person at <name>/latest and <name>/latest.json (latest.go), and
// anonymously through the public ingress (public.go). DELETE answers 405;
// everything else 404, in plain text.
//
// The volume: apk/<repository>/<name>/<name>-<version>.apk, one file per
// version. The repository is always the seeded row "apk". Each file has its
// stored_file row and an apk_file row with the name, the version, the two
// headers' values and the publish time.
//
// A version never changes: a second PUT answers 409, also for the same bytes.
//
// For the GC and the explorer: List, Versions, Latest, Find, Delete and
// DeleteIf (api.go).
package apk

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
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
// itself: the catch-all 404 and the 405 for DELETE are this package's.
const Mount = "/artifacts/apk"

// Repository is the one repository of this wire: the path has no repository
// segment.
const Repository = "apk"

// ContentType is the media type of an APK.
const ContentType = "application/vnd.android.package-archive"

// The headers a publish carries. Both are required. They are not the
// X-Qits-Apk-* names of the epic's dossier: the gate strips every X-Qits-*
// header of a caller (auth.Normalizer), so such a header never reaches the
// route.
const (
	HeaderVersionCode = "X-Artifacts-Apk-Version-Code"
	HeaderCertificate = "X-Artifacts-Apk-Certificate-Sha256"
)

const cacheForever = "public, max-age=31536000, immutable"

// The names a version may not take: they would read as the latest routes.
var reservedVersions = map[string]bool{"latest": true, "latest.json": true}

var (
	// filePath is BASE/NAME/VERSION, the daemon grammar: no percent-encoded forms.
	filePath = regexp.MustCompile(`^` + Mount + `/(` + nameGrammar + `)/([A-Za-z0-9][A-Za-z0-9._+-]{0,127})$`)
	// versionCode is a positive decimal integer, no sign, no leading zero.
	versionCode = regexp.MustCompile(`^[1-9][0-9]{0,18}$`)
	// certificateHex and certificatePairs are the two spellings of a
	// SHA-256 certificate digest.
	certificateHex   = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
	certificatePairs = regexp.MustCompile(`^[0-9A-F]{2}(:[0-9A-F]{2}){31}$`)
)

// nameGrammar is a package name in the store: lower case, as a repository name.
const nameGrammar = `[a-z0-9][a-z0-9._-]{0,63}`

// Family is this package's entry in internal/families.
func Family() app.Family { return app.Family{Name: "apk", Register: Register} }

// Register registers the mount and claims the publish surface.
func Register(mux app.Mux, d *app.Deps) {
	// Only a CI run publishes here. The guard refuses everyone else before
	// the route, in this family's body shape (Refuse).
	d.Guard.Claim(ingress.Surface{Prefix: Mount + "/", Methods: []string{http.MethodPut}, Refuse: Refuse})
	d.CountWith(repositories.APKPackages.Key, func(ctx context.Context, repository string) (int64, int64, error) {
		row, err := store.New(d.DB).ApkCount(ctx, repository)
		return row.Items, row.Bytes, err
	})
	h := &handler{d: d, segments: newSegmentCache(DefaultSegmentSize, segmentCacheLimit)}
	h.read = d.Read(http.HandlerFunc(h.serveRead))
	h.latestRead = d.Roles(LatestRoles...)(http.HandlerFunc(h.latest))
	mux.Handle(Mount, h)
	mux.Handle(Mount+"/", h)
}

// Refuse is the body of a refused publish on this surface: plain text, the
// sentence and a newline.
var Refuse ingress.Refusal = ingress.RefusePlain

type handler struct {
	d *app.Deps
	// read is serveRead behind the four read roles.
	read http.Handler
	// latestRead is latest behind LatestRoles (latest.go).
	latestRead http.Handler
	// segments caches per-segment SHA-256 digests for latest.json.
	segments *segmentCache
}

// ServeHTTP is the route table. The path is matched as the client sent it.
func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.EscapedPath()
	if (r.Method == http.MethodGet || r.Method == http.MethodHead) && latestPath.MatchString(path) {
		h.serveLatest(w, r)
		return
	}
	if m := filePath.FindStringSubmatch(path); m != nil {
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			h.read.ServeHTTP(w, r)
			return
		case http.MethodPut:
			h.publish(w, r, m[1], m[2])
			return
		}
	}
	if r.Method == http.MethodDelete && strings.HasPrefix(path, Mount+"/") {
		httpkit.Text(w, http.StatusMethodNotAllowed, "this apk repository does not implement delete")
		return
	}
	httpkit.Text(w, http.StatusNotFound, "not a route this apk repository serves: "+path)
}

func (h *handler) serveRead(w http.ResponseWriter, r *http.Request) {
	m := filePath.FindStringSubmatch(r.URL.EscapedPath())
	h.serve(w, r, m[1], m[2])
}

// repository checks the seeded row. A database error is a 500, never a 404.
func repository(w http.ResponseWriter, r *http.Request, d *app.Deps) bool {
	_, err := repositories.Find(r.Context(), d.DB, Repository, repositories.APKPackages)
	switch {
	case err == nil:
		return true
	case errors.Is(err, repositories.ErrNotFound), errors.Is(err, repositories.ErrWrongType):
		httpkit.Text(w, http.StatusNotFound, "no such apk repository '"+Repository+
			`'; create it with PUT /artifacts/api/repositories/`+Repository+` {"type":"apk-packages"}`)
	default:
		fail(w, r, d, "finding the apk repository", err)
	}
	return false
}

// fail logs err and answers the family's 500.
func fail(w http.ResponseWriter, r *http.Request, d *app.Deps, what string, err error) {
	d.LogFailure(r, what+" failed", err)
	httpkit.Text(w, http.StatusInternalServerError, "internal apk repository error")
}

func (h *handler) serve(w http.ResponseWriter, r *http.Request, name, version string) {
	d, ctx := h.d, r.Context()
	if !repository(w, r, d) {
		return
	}
	row, err := store.New(d.DB).ApkGetFile(ctx, store.ApkGetFileParams{Repository: Repository, Name: name, Version: version})
	if errors.Is(err, pgx.ErrNoRows) {
		httpkit.Text(w, http.StatusNotFound, "no such apk: "+name+" version "+version)
		return
	}
	if err != nil {
		fail(w, r, d, "reading an apk's row", err)
		return
	}
	send(w, r, d, row, cacheForever)
}

// send serves the bytes of one version with its headers, and counts the
// read. A HEAD counts as a read too: the GC reads this time.
func send(w http.ResponseWriter, r *http.Request, d *app.Deps, row store.ApkFile, cache string) {
	f, _, err := d.Volume.OpenFile(row.Path)
	if errors.Is(err, blobfs.ErrNotFound) {
		httpkit.Text(w, http.StatusNotFound, "the bytes of "+row.Name+" "+row.Version+" are not stored")
		return
	}
	if err != nil {
		fail(w, r, d, "opening an apk", err)
		return
	}
	defer f.Close()
	if err := store.New(d.DB).ApkTouchFile(r.Context(), store.ApkTouchFileParams{
		Repository: row.Repository, Name: row.Name, Version: row.Version, Now: stamp(d.Clock()),
	}); err != nil {
		d.Log.Warn("touching an apk failed", "error", err)
	}
	etag := `"` + row.Sha256 + `"`
	start, end, status, ok := parseByteRange(r.Header, row.SizeBytes, etag)
	if ok && status == http.StatusPartialContent {
		if _, err := f.Seek(start, io.SeekStart); err != nil {
			fail(w, r, d, "seeking an apk", err)
			return
		}
	}
	header := w.Header()
	header.Set("Accept-Ranges", "bytes")
	header.Set("ETag", etag)
	header.Set("Cache-Control", cache)
	header.Set(HeaderVersionCode, strconv.FormatInt(row.VersionCode, 10))
	header.Set(HeaderCertificate, row.CertificateSha256)
	if !ok {
		header.Set("Content-Range", "bytes */"+strconv.FormatInt(row.SizeBytes, 10))
		header.Set("Content-Length", "0")
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}
	header.Set("Content-Type", ContentType)
	header.Set("Content-Disposition", `attachment; filename="`+FileName(row.Name, row.Version)+`"`)
	if status == http.StatusPartialContent {
		header.Set("Content-Range", "bytes "+strconv.FormatInt(start, 10)+"-"+strconv.FormatInt(end-1, 10)+"/"+strconv.FormatInt(row.SizeBytes, 10))
	}
	_ = httpkit.SendFile(w, r, status, f, end-start, d.Config.DownloadStallTimeout)
}

// FileName is the name a download saves as: <name>-<version>.apk.
func FileName(name, version string) string { return name + "-" + version + ".apk" }

// ParseVersionCode reads X-Artifacts-Apk-Version-Code: a positive decimal integer
// that fits a bigint.
func ParseVersionCode(v string) (int64, bool) {
	if !versionCode.MatchString(v) {
		return 0, false
	}
	n, err := strconv.ParseInt(v, 10, 64)
	return n, err == nil && n > 0
}

// ParseCertificate reads X-Artifacts-Apk-Certificate-Sha256: 64 hex characters
// in either case, or 32 upper-case pairs joined by colons. It returns the
// digest as 64 lower-case hex characters.
func ParseCertificate(v string) (string, bool) {
	switch {
	case certificateHex.MatchString(v):
		return strings.ToLower(v), true
	case certificatePairs.MatchString(v):
		return strings.ToLower(strings.ReplaceAll(v, ":", "")), true
	}
	return "", false
}

// headers reads and checks the two publish headers. It answers the 400
// itself and then returns false.
func headers(w http.ResponseWriter, r *http.Request) (code int64, certificate string, ok bool) {
	refuse := func(message string) {
		httpkit.Close(w) // the body is not read
		httpkit.Text(w, http.StatusBadRequest, message)
	}
	raw := strings.TrimSpace(r.Header.Get(HeaderVersionCode))
	if raw == "" {
		refuse("the header " + HeaderVersionCode + " is required: the package's versionCode")
		return 0, "", false
	}
	if code, ok = ParseVersionCode(raw); !ok {
		refuse(HeaderVersionCode + " must be a positive integer, not '" + raw + "'")
		return 0, "", false
	}
	raw = strings.TrimSpace(r.Header.Get(HeaderCertificate))
	if raw == "" {
		refuse("the header " + HeaderCertificate + " is required: the SHA-256 of the signing certificate")
		return 0, "", false
	}
	if certificate, ok = ParseCertificate(raw); !ok {
		refuse(HeaderCertificate + " must be a SHA-256: 64 hex characters, or 32 upper-case pairs separated by colons")
		return 0, "", false
	}
	return code, certificate, true
}

// stored are the facts of one publish.
type stored struct {
	name, version string
	versionCode   int64
	certificate   string
	publishedAt   time.Time
	source        string
	publisher     string
}

// storeFile writes the file, its stored_file row and the apk_file row in one
// step. The first writer of a version wins: the outcome says so.
func storeFile(ctx context.Context, d *app.Deps, temp *blobfs.Temp, s stored) (files.Outcome, store.StoredFile, error) {
	path, err := repositories.Path(repositories.APKPackages, Repository, s.name, FileName(s.name, s.version))
	if err != nil {
		temp.Discard()
		return 0, store.StoredFile{}, err
	}
	sha, size := temp.SHA256(), temp.Size()
	return d.Files.Publish(ctx, temp, files.New{
		Path: path, Repository: Repository, ContentType: ContentType, PublishedBy: s.publisher, Source: s.source,
	}, func(q *store.Queries) error {
		return q.ApkInsertFile(ctx, store.ApkInsertFileParams{
			Repository: Repository, Name: s.name, Version: s.version, Path: path, Sha256: sha, SizeBytes: size,
			VersionCode: s.versionCode, CertificateSha256: s.certificate, PublishedAt: stamp(s.publishedAt), Source: s.source,
		})
	})
}

func (h *handler) publish(w http.ResponseWriter, r *http.Request, name, version string) {
	d, ctx := h.d, r.Context()
	if !repository(w, r, d) {
		return
	}
	switch refusal, err := releaseorigin.MayPublish(ctx, d.DB, d.Log, "apk", name); {
	case err != nil:
		fail(w, r, d, "reading who releases an apk", err)
		return
	case refusal != "":
		httpkit.Close(w)
		httpkit.Text(w, http.StatusForbidden, refusal)
		return
	}
	if reservedVersions[version] {
		httpkit.Close(w)
		httpkit.Text(w, http.StatusBadRequest, "'"+version+"' is not a version: it names the public route")
		return
	}
	code, certificate, ok := headers(w, r)
	if !ok {
		return
	}
	conflict := func(sha string) {
		httpkit.Text(w, http.StatusConflict, "version "+version+" of "+name+" is already published (sha256:"+sha+
			"); apk versions are immutable — publish a new version")
	}
	q := store.New(d.DB)
	key := store.ApkGetFileParams{Repository: Repository, Name: name, Version: version}
	// Refuse a known version before the upload: an APK is large.
	existing, err := q.ApkGetFile(ctx, key)
	switch {
	case err == nil:
		httpkit.Close(w)
		conflict(existing.Sha256)
		return
	case !errors.Is(err, pgx.ErrNoRows):
		fail(w, r, d, "reading an apk's row", err)
		return
	}
	temp, err := d.Volume.Stage(ctx, httpkit.Upload(w, r, d.Config.UploadIdleTimeout), blobfs.WriteOptions{MaxBytes: d.Config.Limits.APK})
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
		httpkit.Text(w, http.StatusBadRequest, "an empty body is not an apk")
		return
	}
	publishedAt := d.Clock().UTC().Truncate(time.Microsecond)
	sha, size := temp.SHA256(), temp.Size()
	outcome, row, err := storeFile(ctx, d, temp, stored{
		name: name, version: version, versionCode: code, certificate: certificate,
		publishedAt: publishedAt, source: files.SourcePublish, publisher: ingress.Publisher(ctx).Subject,
	})
	switch {
	case err != nil:
		fail(w, r, d, "publishing an apk", err)
	case outcome != files.Created:
		// Another writer won this version between the check and the insert.
		conflict(row.Sha256)
	default:
		writeJSON(w, http.StatusCreated, receipt{
			Name: name, Version: version, VersionCode: code, Digest: "sha256:" + sha, SizeBytes: size,
			CertificateSha256: certificate, PublishedAt: httpkit.Instant(publishedAt),
		})
	}
}

// receipt is the answer of a publish.
type receipt struct {
	Name              string `json:"name"`
	Version           string `json:"version"`
	VersionCode       int64  `json:"versionCode"`
	Digest            string `json:"digest"`
	SizeBytes         int64  `json:"sizeBytes"`
	CertificateSha256 string `json:"certificateSha256"`
	PublishedAt       string `json:"publishedAt"`
}

func stamp(t time.Time) pgtype.Timestamptz {
	return pgtype.Timestamptz{Time: t.UTC().Truncate(time.Microsecond), Valid: true}
}

// writeJSON writes v compact, "<" and "&" not escaped, no trailing newline.
func writeJSON(w http.ResponseWriter, status int, v any) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	buf.Truncate(buf.Len() - 1) // the encoder's newline
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(buf.Len()))
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}
