package gomod

import (
	"context"
	"errors"
	"net/http"
	"os"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/contenthash"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/ingress"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
)

var (
	// errRemoved: the GC deleted the version while one of its files was being published.
	errRemoved = errors.New("gomod: the version was removed during the publish")
	// errCrossFile: the zip's go.mod and the .mod are not the same bytes.
	errCrossFile = errors.New("gomod: the zip's go.mod differs from the published .mod")
)

// publish answers PUT <module>/@v/<version>.mod|.zip|.info: one file per
// request, the raw bytes as the body. The publish guard has let only a CI
// run in. Every check before the body is read answers without reading it.
func (h *handler) publish(w http.ResponseWriter, r *http.Request, repository, tail string) {
	ctx := r.Context()
	if !h.repository(w, r, repository) {
		return
	}
	req, ok := parseTail(tail)
	if !ok || !req.isFile() {
		fail(w, http.StatusMethodNotAllowed, "only <module>/@v/<version>.mod, .zip and .info can be published")
		return
	}
	module, why := decodeModule(req.module)
	if why != "" {
		fail(w, http.StatusBadRequest, "invalid module path "+req.module+": "+why)
		return
	}
	if prefix := h.modulePrefix(); prefix != "" && !isUnder(module, prefix) {
		fail(w, http.StatusForbidden, module+" is not under the platform's module prefix "+prefix)
		return
	}
	version, ok := Unescape(req.version)
	parsed, canonical := ParseVersion(version)
	if !ok || !canonical {
		fail(w, http.StatusBadRequest, "invalid version "+req.version+": not a canonical semantic version (vMAJOR.MINOR.PATCH, no leading zeros)")
		return
	}
	if mismatch := parsed.checkAgainst(module); mismatch != "" {
		fail(w, http.StatusBadRequest, mismatch)
		return
	}
	// The content hash is checked on every kind and recorded for the zip only.
	contentHash, sent := "", len(r.Header.Values(contenthash.Header)) > 0
	if sent {
		if contentHash = r.Header.Get(contenthash.Header); !contenthash.Valid(contentHash) {
			fail(w, http.StatusBadRequest, contenthash.Header+" '"+contentHash+"' is not v<n>:<alg>:<hex>")
			return
		}
	}
	c := coordinate{repository, module, version, req.module, req.version}
	if _, err := filePath(repository, req.module, req.version, req.kind); err != nil {
		fail(w, http.StatusBadRequest, "invalid module path "+req.module+": a path element is too long to store")
		return
	}

	// A version that only the Java store has is published too. Copy it
	// first: the immutability rule below then compares the real bytes.
	// "Cannot tell" refuses the publish; it is never read as "absent".
	rows, err := h.d.Queries().GomodFilesOfVersion(ctx, store.GomodFilesOfVersionParams{Repository: repository, ModulePath: module, Version: version})
	if err != nil {
		h.d.Fail(w, "go publish", err)
		return
	}
	if !visible(kindsOf(rows)) {
		there, err := h.upstreamHas(ctx, upstream.CallerOf(r), c)
		if err != nil && !absent(err) {
			h.publishCheckFailed(w, c, err)
			return
		}
		if there {
			_, err = h.copyVersion(ctx, upstream.CallerOf(r), c)
		}
		if err != nil && !absent(err) {
			httpkit.Close(w)
			h.upstreamFailed(w, err)
			return
		}
	}

	// Stream the body to a temp file on the volume, with the kind's cap.
	limit := h.capOf(req.kind)
	temp, err := h.d.Volume.Stage(ctx, httpkit.Upload(w, r, h.d.Config.UploadIdleTimeout), blobfs.WriteOptions{MaxBytes: limit})
	var tooLarge *blobfs.TooLargeError
	switch {
	case err == nil:
	case httpkit.UploadFailure(w, err): // the bare 413 of the global ceiling
		return
	case errors.As(err, &tooLarge):
		fail(w, http.StatusRequestEntityTooLarge, httpkit.CapMessage(tooLarge.Limit))
		return
	default:
		fail(w, http.StatusBadRequest, "the upload stream failed: "+err.Error())
		return
	}
	defer temp.Discard() // a refused file leaves nothing behind

	// The file's own check, outside the lock.
	f, err := temp.Open()
	if err != nil {
		h.d.Fail(w, "go publish", err)
		return
	}
	goModSHA256, err := checkFile(req.kind, module, version, f)
	f.Close()
	var refused *refusal
	if errors.As(err, &refused) {
		fail(w, refused.status, refused.message)
		return
	}
	if err != nil {
		h.d.Fail(w, "go publish", err)
		return
	}

	if err := h.d.Queries().GomodEnsureVersion(ctx, store.GomodEnsureVersionParams{Repository: repository, ModulePath: module, Version: version}); err != nil {
		h.d.Fail(w, "go publish", err)
		return
	}
	publisher := ""
	if claims := ingress.Publisher(ctx); claims != nil {
		publisher = claims.Subject
	}
	outcome, err := h.store(ctx, temp, newFile{coordinate: c, kind: req.kind, goModSHA256: goModSHA256, publishedBy: publisher})
	switch {
	case errors.Is(err, errRemoved):
		fail(w, http.StatusConflict, module+"@"+version+" was removed during the publish")
		return
	case errors.Is(err, errCrossFile):
		fail(w, http.StatusBadRequest, "the zip's go.mod differs from the published .mod")
		return
	case err != nil:
		h.d.Fail(w, "go publish", err)
		return
	case outcome == files.Different:
		fail(w, http.StatusForbidden, "cannot publish over the existing ."+req.kind+" of "+module+"@"+version+" — a published version is immutable; publish a new version")
		return
	}
	// Created, or the same bytes again: both are a success. The content
	// hash is recorded after the file is stored, so its 409 leaves the zip.
	if sent && req.kind == KindZip {
		err := contenthash.Record(ctx, h.d, upstream.CallerOf(r), contenthash.Entry{
			Repository: repository, Ecosystem: contenthash.Go, Name: module, Version: version, Value: contentHash,
		})
		var conflict *contenthash.ConflictError
		switch {
		case errors.As(err, &conflict):
			fail(w, http.StatusConflict, conflict.Error())
			return
		case err != nil && h.d.Upstream.Enabled():
			h.upstreamFailed(w, err) // the Java ledger could not be asked
			return
		case err != nil:
			h.d.Fail(w, "go content hash", err)
			return
		}
	}
	respond(w, http.StatusCreated, textType, "", []byte("stored\n"))
}

func (h *handler) capOf(kind string) int64 {
	switch kind {
	case KindZip:
		return h.d.Config.Limits.GoZip
	case KindMod:
		return MaxModBytes
	}
	return MaxInfoBytes
}

// checkFile runs the check of one kind on the staged bytes. For a zip it
// returns the SHA-256 of the zip's root go.mod.
func checkFile(kind, module, version string, f *os.File) (goModSHA256 string, err error) {
	switch kind {
	case KindMod:
		return "", checkMod(module, f)
	case KindZip:
		return checkZip(module, version, f)
	}
	return "", checkInfo(version, f)
}

// newFile is one file to store, from a publish or from a copy.
type newFile struct {
	coordinate
	kind        string
	goModSHA256 string     // zip only; "" when the zip has no go.mod
	createdAt   *time.Time // nil: now
	publishedBy string
	source      string // "" is a publish
}

// store writes one file with its rows. In one transaction it takes the
// version's lock, runs the cross-file check on rows, and inserts; the file
// is put in place before the commit. The first writer of a path wins: the
// same bytes again are files.Same, other bytes are files.Different.
//
// The lock is a Postgres row lock, so it holds between two processes.
func (h *handler) store(ctx context.Context, temp *blobfs.Temp, f newFile) (files.Outcome, error) {
	path, err := filePath(f.repository, f.escapedModule, f.escapedVersion, f.kind)
	if err != nil {
		return 0, err
	}
	sha256 := temp.SHA256()
	key := store.GomodFilesOfVersionParams{Repository: f.repository, ModulePath: f.module, Version: f.version}
	outcome, _, err := h.d.Files.Publish(ctx, temp, files.New{
		Path: path, Repository: f.repository, ContentType: contentTypeOf(f.kind), PublishedBy: f.publishedBy, Source: f.source,
	}, func(q *store.Queries) error {
		if _, err := q.GomodLockVersion(ctx, store.GomodLockVersionParams(key)); errors.Is(err, pgx.ErrNoRows) {
			return errRemoved
		} else if err != nil {
			return err
		}
		rows, err := q.GomodFilesOfVersion(ctx, key)
		if err != nil {
			return err
		}
		others := kindsOf(rows)
		switch f.kind {
		case KindMod:
			if zip, ok := others[KindZip]; ok && zip.GoModSha256 != nil && *zip.GoModSha256 != sha256 {
				return errCrossFile
			}
		case KindZip:
			if mod, ok := others[KindMod]; ok && f.goModSHA256 != "" && f.goModSHA256 != mod.Sha256 {
				return errCrossFile
			}
		}
		params := store.GomodInsertFileParams{Repository: f.repository, ModulePath: f.module, Version: f.version, Kind: f.kind, Path: path}
		if f.createdAt != nil {
			params.CreatedAt = pgtype.Timestamptz{Time: *f.createdAt, Valid: true}
		}
		if f.goModSHA256 != "" {
			params.GoModSha256 = &f.goModSHA256
		}
		return q.GomodInsertFile(ctx, params)
	})
	return outcome, err
}
