package backfill

import (
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/docs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/daemonsgc"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/docsgc"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/engine"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/gogc"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/mavengc"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/npmgc"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/ocigc"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/sbomgc"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc/settings"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/oci"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
)

// The release (qits-3560): once this store holds a whole copy of an item,
// the Java service forgets it, so its disk space comes back.
//
//	POST /artifacts/api/migration/release?type=<type>&dryRun=false
//
// For each type it pages the Java census. An item is released only when
// this store holds the same identity and every blob the census lists for it:
// the identity names a blob with that digest, and the file is on the volume
// with that size (a file up to 4 MiB is hashed again). Only such items go to
// the Java forget, in batches of 200. dryRun (the default) sends nothing.
//
// It only reads this store, so it is safe beside copy-on-read and a
// backfill: an item that is being copied is not whole yet and stays in the
// Java store. One release runs at a time, in either process (app.Lock).

const (
	releasePath = "/artifacts/api/migration/release"
	censusPath  = "/artifacts/api/migration/census"
	forgetPath  = "/artifacts/api/migration/forget"
	// ReleaseLock is the advisory lock of a release (app.Lock).
	ReleaseLock = "backfill:release"
	// censusPage is the page size asked of the census (its maximum).
	censusPage = 500
	// forgetBatch is the most items one forget call carries (its maximum).
	forgetBatch = 200
	// censusBytes caps one census page. It is held in memory.
	censusBytes = 64 << 20
	// derivedUpTo is the largest Java blob that may be a maven checksum
	// file (sha512 in hex: 128 bytes).
	derivedUpTo = 128
)

// releaseTypes are the types of the census, in its order.
var releaseTypes = []repositories.Type{
	repositories.OCIImages, repositories.MavenPackages, repositories.NPMPackages, repositories.GoModules,
	repositories.Docs, repositories.DaemonBinaries, repositories.SBOMs, repositories.CIBaselines,
}

// ReleaseReport is the answer of a release.
type ReleaseReport struct {
	StartedAt  time.Time `json:"startedAt"`
	FinishedAt time.Time `json:"finishedAt"`
	// DryRun: nothing was sent to the forget.
	DryRun   bool   `json:"dryRun"`
	Upstream string `json:"upstream"`
	// The sums over the types.
	ReleaseFigures
	// Disk is the disk figures of the last forget answer; null when none.
	Disk  json.RawMessage `json:"disk"`
	Types []ReleaseType   `json:"types"`
}

// ReleaseFigures are the counts of a release.
type ReleaseFigures struct {
	// Census: items the census listed. Verified: held here whole.
	Census   int `json:"census"`
	Verified int `json:"verified"`
	// Forgotten, Unknown and Failed are the forget's answers.
	Forgotten int `json:"forgotten"`
	Unknown   int `json:"unknown"`
	Failed    int `json:"failed"`
	// NotCopied: the identity is not here. Incomplete: it is here, but a
	// blob is missing or differs. Neither is ever forgotten.
	NotCopied  int `json:"notCopied"`
	Incomplete int `json:"incomplete"`
	// BlobsUnlinked and BytesUnlinked are the Java answers, summed.
	BlobsUnlinked int64 `json:"blobsUnlinked"`
	BytesUnlinked int64 `json:"bytesUnlinked"`
}

func (f *ReleaseFigures) add(o ReleaseFigures) {
	f.Census += o.Census
	f.Verified += o.Verified
	f.Forgotten += o.Forgotten
	f.Unknown += o.Unknown
	f.Failed += o.Failed
	f.NotCopied += o.NotCopied
	f.Incomplete += o.Incomplete
	f.BlobsUnlinked += o.BlobsUnlinked
	f.BytesUnlinked += o.BytesUnlinked
}

// ReleaseType is one type's line. The lists name at most 500 items each.
type ReleaseType struct {
	Type string `json:"type"`
	// Error is why the type stopped early; null when it ran to the end.
	Error *string `json:"error"`
	ReleaseFigures
	Disk            json.RawMessage `json:"disk"`
	FailedItems     []ReleaseItem   `json:"failedItems"`
	UnknownItems    []ReleaseItem   `json:"unknownItems"`
	NotCopiedItems  []ReleaseItem   `json:"notCopiedItems"`
	IncompleteItems []ReleaseItem   `json:"incompleteItems"`
}

// ReleaseItem is one item; Reason says why it is in its list.
type ReleaseItem struct {
	Type       string `json:"type"`
	Repository string `json:"repository"`
	Identity   string `json:"identity"`
	Reason     string `json:"reason,omitempty"`
}

// censusItem is one item of the Java census.
type censusItem struct {
	Type       string       `json:"type"`
	Repository string       `json:"repository"`
	Identity   string       `json:"identity"`
	Blobs      []censusBlob `json:"blobs"`
}

type censusBlob struct {
	Digest string `json:"digest"`
	Size   int64  `json:"size"`
}

type censusPageJSON struct {
	Items      []censusItem `json:"items"`
	NextCursor *string      `json:"nextCursor"`
}

// forgetItem is an item as the forget takes it and answers it.
type forgetItem struct {
	Type       string `json:"type"`
	Repository string `json:"repository"`
	Identity   string `json:"identity"`
}

type forgetRequest struct {
	Items []forgetItem `json:"items"`
}

type forgetAnswer struct {
	Forgotten []forgetItem `json:"forgotten"`
	Unknown   []forgetItem `json:"unknown"`
	Failed    []struct {
		Item  forgetItem `json:"item"`
		Error string     `json:"error"`
	} `json:"failed"`
	BlobsUnlinked int64           `json:"blobsUnlinked"`
	BytesUnlinked int64           `json:"bytesUnlinked"`
	Disk          json.RawMessage `json:"disk"`
}

// releaseQuery reads the query. ok is false when it answered 400.
func releaseQuery(rw http.ResponseWriter, r *http.Request) (types []repositories.Type, dryRun, ok bool) {
	q := r.URL.Query()
	dryRun = true
	if v := q.Get("dryRun"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			httpkit.Message(rw, http.StatusBadRequest, "dryRun must be true or false, not "+strconv.Quote(v))
			return nil, false, false
		}
		dryRun = b
	}
	asked := q["type"]
	if len(asked) == 0 {
		return releaseTypes, dryRun, true
	}
	want := map[string]bool{}
	for _, a := range asked {
		known := false
		for _, t := range releaseTypes {
			if t.Wire() == a {
				known = true
			}
		}
		if !known {
			names := make([]string, 0, len(releaseTypes))
			for _, t := range releaseTypes {
				names = append(names, t.Wire())
			}
			httpkit.Message(rw, http.StatusBadRequest, "unknown type "+strconv.Quote(a)+"; known: "+strings.Join(names, ", "))
			return nil, false, false
		}
		want[a] = true
	}
	for _, t := range releaseTypes {
		if want[t.Wire()] {
			types = append(types, t)
		}
	}
	return types, dryRun, true
}

func (w *worker) serveRelease(rw http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if !w.d.Upstream.Enabled() {
		httpkit.Message(rw, http.StatusConflict, "the release did not start: "+upstreamOff)
		return
	}
	types, dryRun, ok := releaseQuery(rw, r)
	if !ok {
		return
	}
	pool, ok := w.d.DB.(app.Acquirer)
	if !ok {
		w.d.Fail(rw, "the release lock", errors.New("the database cannot hand out a connection"))
		return
	}
	unlock, got, err := app.Lock(ctx, pool, ReleaseLock)
	if err != nil {
		w.d.Fail(rw, "the release lock", err)
		return
	}
	if !got {
		httpkit.Message(rw, http.StatusConflict, "a release runs already; try again when it ends")
		return
	}
	defer unlock()
	report, err := w.release(ctx, types, dryRun)
	if err != nil {
		if ctx.Err() != nil {
			w.d.Log.Info("release: the request ended; stopped", "error", err)
			return
		}
		w.d.Fail(rw, "the release", err)
		return
	}
	httpkit.JSON(rw, http.StatusOK, report)
}

// release runs the types one after another. An error is returned only when
// ctx ends; a type that fails says so in its line.
func (w *worker) release(ctx context.Context, types []repositories.Type, dryRun bool) (ReleaseReport, error) {
	out := ReleaseReport{StartedAt: w.now().UTC(), DryRun: dryRun, Upstream: "on", Disk: json.RawMessage("null"), Types: []ReleaseType{}}
	for _, t := range types {
		line := ReleaseType{Type: t.Wire(), Disk: json.RawMessage("null"),
			FailedItems: []ReleaseItem{}, UnknownItems: []ReleaseItem{}, NotCopiedItems: []ReleaseItem{}, IncompleteItems: []ReleaseItem{}}
		if err := w.releaseType(ctx, t, dryRun, &line); err != nil {
			if ctx.Err() != nil {
				return out, ctx.Err()
			}
			why := err.Error()
			line.Error = &why
		}
		w.d.Log.Info("release: type done", "type", line.Type, "dryRun", dryRun, "census", line.Census, "verified", line.Verified,
			"forgotten", line.Forgotten, "notCopied", line.NotCopied, "incomplete", line.Incomplete, "failed", line.Failed,
			"bytesUnlinked", line.BytesUnlinked, "error", line.Error)
		out.ReleaseFigures.add(line.ReleaseFigures)
		if string(line.Disk) != "null" {
			out.Disk = line.Disk
		}
		out.Types = append(out.Types, line)
	}
	out.FinishedAt = w.now().UTC()
	return out, nil
}

// note appends an item to a capped list.
func note(list *[]ReleaseItem, it ReleaseItem) {
	if len(*list) < listed {
		*list = append(*list, it)
	}
}

// releaseType pages the census of one type, checks each item, and sends the
// whole ones to the forget.
func (w *worker) releaseType(ctx context.Context, t repositories.Type, dryRun bool, line *ReleaseType) error {
	held, err := w.holdings(ctx, t)
	if err != nil {
		return fmt.Errorf("reading this store: %w", err)
	}
	var batch []forgetItem
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		sent := batch
		batch = nil
		if dryRun {
			return nil
		}
		return w.forget(ctx, t, sent, line)
	}
	cursor := ""
	seen := map[string]bool{}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		path := censusPath + "?type=" + url.QueryEscape(t.Wire()) + "&limit=" + strconv.Itoa(censusPage)
		if cursor != "" {
			path += "&cursor=" + url.QueryEscape(cursor)
		}
		var page censusPageJSON
		if err := w.d.Upstream.GetJSON(ctx, upstream.Service(), path, censusBytes, &page); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// What is verified so far is still whole here: send it.
			if ferr := flush(); ferr != nil {
				return ferr
			}
			return fmt.Errorf("the Java census: %w", err)
		}
		for _, it := range page.Items {
			line.Census++
			item := ReleaseItem{Type: it.Type, Repository: it.Repository, Identity: it.Identity}
			if it.Type != t.Wire() {
				line.Incomplete++
				item.Reason = "the census lists it under " + t.Wire()
				note(&line.IncompleteItems, item)
				continue
			}
			c, here := held[keyOf(t, it.Repository, it.Identity)]
			if !here {
				line.NotCopied++
				note(&line.NotCopiedItems, item)
				continue
			}
			reason, err := w.whole(ctx, t, c, it.Blobs)
			if err != nil {
				return err
			}
			if reason != "" {
				line.Incomplete++
				item.Reason = reason
				note(&line.IncompleteItems, item)
				continue
			}
			line.Verified++
			batch = append(batch, forgetItem{Type: it.Type, Repository: it.Repository, Identity: it.Identity})
			if len(batch) == forgetBatch {
				if err := flush(); err != nil {
					return err
				}
			}
		}
		if page.NextCursor == nil || *page.NextCursor == "" {
			return flush()
		}
		if seen[*page.NextCursor] {
			if err := flush(); err != nil {
				return err
			}
			return errors.New("the Java census answered a cursor it answered before")
		}
		seen[*page.NextCursor] = true
		cursor = *page.NextCursor
	}
}

// forget sends one batch. A failed call counts every item of the batch as
// failed and stops the type.
func (w *worker) forget(ctx context.Context, t repositories.Type, sent []forgetItem, line *ReleaseType) error {
	var got forgetAnswer
	err := w.d.Upstream.PostJSON(ctx, upstream.Service(), forgetPath, forgetRequest{Items: sent}, censusBytes, &got)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		for _, it := range sent {
			line.Failed++
			note(&line.FailedItems, ReleaseItem{Type: it.Type, Repository: it.Repository, Identity: it.Identity, Reason: "the forget call failed: " + err.Error()})
		}
		return fmt.Errorf("the Java forget: %w", err)
	}
	answered := map[forgetItem]bool{}
	line.Forgotten += len(got.Forgotten)
	for _, it := range got.Forgotten {
		answered[it] = true
	}
	for _, it := range got.Unknown {
		answered[it] = true
		line.Unknown++
		note(&line.UnknownItems, ReleaseItem{Type: it.Type, Repository: it.Repository, Identity: it.Identity})
	}
	for _, f := range got.Failed {
		answered[f.Item] = true
		line.Failed++
		note(&line.FailedItems, ReleaseItem{Type: f.Item.Type, Repository: f.Item.Repository, Identity: f.Item.Identity, Reason: f.Error})
	}
	for _, it := range sent {
		if !answered[it] {
			line.Failed++
			note(&line.FailedItems, ReleaseItem{Type: it.Type, Repository: it.Repository, Identity: it.Identity, Reason: "the forget answer does not name it"})
		}
	}
	line.BlobsUnlinked += got.BlobsUnlinked
	line.BytesUnlinked += got.BytesUnlinked
	if len(got.Disk) > 0 && string(got.Disk) != "null" {
		line.Disk = got.Disk
	}
	return nil
}

// keyOf is the key of a census item in this store. The census spells each
// identity as the Java GC plan does, which is how the Go GC names it too
// (the Shell functions of internal/gc). A CI baseline is its blob id; the
// census may spell it with "sha256:".
func keyOf(t repositories.Type, repository, identity string) engine.Key {
	if t.Key == repositories.CIBaselines.Key {
		identity = strings.TrimPrefix(identity, "sha256:")
	}
	return engine.Key{Repository: repository, Identity: identity}
}

// holdings are this store's identities of a type, with their blobs, as the
// GC names them.
func (w *worker) holdings(ctx context.Context, t repositories.Type) (map[engine.Key]engine.Candidate, error) {
	var list []engine.Candidate
	var err error
	none := settings.Settings{} // Enumerate reads no setting.
	switch t.Key {
	case repositories.OCIImages.Key:
		list, err = ocigc.New(w.d, none).Enumerate(ctx)
	case repositories.MavenPackages.Key:
		list, err = mavengc.New(w.d, none).Enumerate(ctx)
	case repositories.NPMPackages.Key:
		list, err = npmgc.New(w.d, none).Enumerate(ctx)
	case repositories.GoModules.Key:
		list, err = gogc.New(w.d, none).Enumerate(ctx)
	case repositories.DaemonBinaries.Key:
		list, err = daemonsgc.New(w.d, none).Enumerate(ctx)
	case repositories.SBOMs.Key:
		list, err = sbomgc.New(w.d, none).Enumerate(ctx)
	case repositories.Docs.Key:
		list, err = w.docsHeld(ctx)
	case repositories.CIBaselines.Key:
		list, err = w.ciHeld(ctx, t)
	default:
		return nil, errors.New("no release for " + t.Wire())
	}
	if err != nil {
		return nil, err
	}
	out := make(map[engine.Key]engine.Candidate, len(list))
	for _, c := range list {
		out[c.Key()] = c
	}
	return out, nil
}

// docsHeld is every docs version, also the changelog sites the GC leaves
// out, named as docsgc names them.
func (w *worker) docsHeld(ctx context.Context) ([]engine.Candidate, error) {
	rows, err := w.d.Queries().ListRepositories(ctx)
	if err != nil {
		return nil, err
	}
	var out []engine.Candidate
	for _, row := range rows {
		if row.Type != repositories.Docs.Key {
			continue
		}
		versions, err := docs.Versions(ctx, w.d.DB, row.Name)
		if err != nil {
			return nil, err
		}
		for _, v := range versions {
			stored, err := docs.VolumeFiles(ctx, w.d.DB, v.Repository, v.Name, v.Version)
			if err != nil {
				return nil, err
			}
			c := docsgc.Shell(v.Repository, v.Name, v.Version)
			for _, f := range stored {
				c.Blobs = append(c.Blobs, engine.FileBlob(f.Path, f.SHA256, f.Size, f.StoredAt))
			}
			out = append(out, c)
		}
	}
	return out, nil
}

// ciHeld is every record of the type's repositories: its identity is its
// blob id, and it holds its file when the bytes are here.
func (w *worker) ciHeld(ctx context.Context, t repositories.Type) ([]engine.Candidate, error) {
	rows, err := w.d.Queries().ListRepositories(ctx)
	if err != nil {
		return nil, err
	}
	var out []engine.Candidate
	for _, row := range rows {
		if row.Type != t.Key {
			continue
		}
		records, err := blobs.List(ctx, w.d.DB, row.Name)
		if err != nil {
			return nil, err
		}
		for _, rec := range records {
			c := engine.Candidate{Repository: row.Name, Identity: rec.BlobID}
			if rec.Path != "" {
				c.Blobs = []engine.Blob{engine.FileBlob(rec.Path, rec.BlobID, rec.SizeBytes, rec.StoredAt)}
			}
			out = append(out, c)
		}
	}
	return out, nil
}

// whole answers "" when this store holds every blob the census lists for
// the item, else why not. The error is only for a failed read.
func (w *worker) whole(ctx context.Context, t repositories.Type, c engine.Candidate, listed []censusBlob) (string, error) {
	if len(listed) == 0 {
		return "the census lists no blobs for it", nil
	}
	byID := map[string]engine.Blob{}
	for _, b := range c.Blobs {
		byID[b.ID] = b
	}
	var derived map[string]int64 // maven: the checksum texts of its files, by sha256
	for _, b := range listed {
		id, ok := strings.CutPrefix(b.Digest, "sha256:")
		if !ok || !isHex64(id) {
			return "the census names a blob that is not a sha256 digest: " + strconv.Quote(b.Digest), nil
		}
		if b.Size < 0 {
			return "the census names a negative size for " + b.Digest, nil
		}
		local, ok := byID[id]
		if !ok {
			// Java stores the checksum files of a maven file; this store
			// builds them on each read. Such a blob is whole here when it is
			// the checksum text of a file of the identity.
			if t.Key == repositories.MavenPackages.Key && b.Size <= derivedUpTo {
				if derived == nil {
					var err error
					if derived, err = w.checksumTexts(ctx, c); err != nil {
						return "", err
					}
				}
				if size, ok := derived[id]; ok && size == b.Size {
					continue
				}
			}
			return "the blob " + b.Digest + " is not here", nil
		}
		path, err := blobPath(local)
		if err != nil {
			return "the blob " + b.Digest + " has no file this check can read", nil
		}
		if reason, err := w.blobHere(ctx, path, b); err != nil || reason != "" {
			return reason, err
		}
	}
	return "", nil
}

// blobPath is the volume path of a blob of a candidate.
func blobPath(b engine.Blob) (string, error) {
	switch {
	case strings.HasPrefix(b.Key, "file:"):
		return strings.TrimPrefix(b.Key, "file:"), nil
	case strings.HasPrefix(b.Key, "oci:"):
		return oci.BlobFile(b.ID)
	}
	return "", errors.New("unknown blob key " + b.Key)
}

// blobHere checks one file against a census blob: it is on the volume, has
// the census size, and, up to 4 MiB, the census digest.
func (w *worker) blobHere(ctx context.Context, path string, b censusBlob) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	f, info, err := w.d.Volume.OpenFile(path)
	if errors.Is(err, blobfs.ErrNotFound) {
		return "the file of " + b.Digest + " is not on the volume", nil
	}
	if err != nil {
		return "", err
	}
	defer f.Close()
	if info.Size != b.Size {
		return "the file of " + b.Digest + " has " + strconv.FormatInt(info.Size, 10) + " bytes, the census says " + strconv.FormatInt(b.Size, 10), nil
	}
	if info.Size <= hashUpTo {
		h := sha256.New()
		if _, err := io.Copy(h, f); err != nil {
			return "", err
		}
		if "sha256:"+hex.EncodeToString(h.Sum(nil)) != b.Digest {
			return "the file of " + b.Digest + " has other bytes", nil
		}
	}
	return "", nil
}

// checksumTexts reads every file of a maven identity once and returns the
// sha256 of each checksum text a maven client may fetch for it (md5, sha1,
// sha256, sha512 in lower-case hex), with its length.
func (w *worker) checksumTexts(ctx context.Context, c engine.Candidate) (map[string]int64, error) {
	out := map[string]int64{}
	for _, b := range c.Blobs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		path, err := blobPath(b)
		if err != nil {
			continue
		}
		f, _, err := w.d.Volume.OpenFile(path)
		if errors.Is(err, blobfs.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		sums := []hash.Hash{md5.New(), sha1.New(), sha256.New(), sha512.New()}
		writers := make([]io.Writer, len(sums))
		for i, h := range sums {
			writers[i] = h
		}
		_, err = io.Copy(io.MultiWriter(writers...), f)
		f.Close()
		if err != nil {
			return nil, err
		}
		for _, h := range sums {
			text := hex.EncodeToString(h.Sum(nil))
			sum := sha256.Sum256([]byte(text))
			out[hex.EncodeToString(sum[:])] = int64(len(text))
		}
	}
	return out, nil
}

func isHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, r := range s {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return false
		}
	}
	return true
}
