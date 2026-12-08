package blobs

import (
	"context"
	"errors"
	"fmt"
	"net/url"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
)

// Import copies one blob from the Java service into this store without a
// client read: the bytes (as the read route stores them) and every record
// the Java list has for the blob (as ImportRecords stores them). id is the
// blob's id on the wire: the SHA-256 of its bytes, lower-case hex.
//
// copied is false and err is nil when there is nothing to do: the file is
// here and a Java record of the blob is here. Then the Java service is not
// asked. bytes is the size of the blob fetched in this call; the list is
// not counted.
//
// The Java list has no filter by id, so a call that needs the records reads
// the whole list of the repository. A backfill of many blobs runs
// ImportRecords for the repository first: then each Import fetches only the
// bytes.
//
// The Java service does not have the blob (or the repository takes no
// blobs): an error that wraps upstream.ErrNotFound. The upstream is off:
// upstream.ErrOff. A body that is not the blob it is named after wraps
// upstream.ErrBroken; nothing is stored then, no file and no record.
func Import(ctx context.Context, d *app.Deps, who upstream.Caller, repository, id string) (copied bool, bytes int64, err error) {
	if !blobID.MatchString(id) {
		return false, 0, fmt.Errorf("%w: not a blob id: %s", upstream.ErrNotFound, id)
	}
	q := d.Queries()
	repo, err := q.GetRepository(ctx, repository)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, 0, fmt.Errorf("blobs: no such artifacts repository: %s", repository)
	}
	if err != nil {
		return false, 0, err
	}
	p := profileOf(repo.Type)
	if p.maxBytes == 0 {
		return false, 0, fmt.Errorf("%w: a %s repository holds no blobs", upstream.ErrNotFound, repo.Type)
	}
	path, err := pathOf(repo.Name, id)
	if err != nil {
		return false, 0, err
	}
	haveFile := true
	if _, err := d.Files.Get(ctx, path); errors.Is(err, files.ErrNotFound) {
		haveFile = false
	} else if err != nil {
		return false, 0, err
	}
	haveRecords, err := q.BlobsHasUpstreamRecord(ctx, store.BlobsHasUpstreamRecordParams{Repository: repo.Name, BlobID: id})
	if err != nil {
		return false, 0, err
	}
	if haveFile && haveRecords {
		return false, 0, nil
	}
	if !d.Upstream.Enabled() {
		return false, 0, upstream.ErrOff
	}
	// The bytes first: a blob the Java service cannot give gets no record.
	if !haveFile {
		// SHA256: a body that is not the blob it is named after is not stored.
		got, err := d.Upstream.Fetch(ctx, who, "/artifacts/api/repositories/"+url.PathEscape(repo.Name)+"/blobs/"+id,
			blobfs.WriteOptions{MaxBytes: p.maxBytes, SHA256: id})
		if err != nil {
			return false, 0, err
		}
		bytes = got.Temp.Size()
		err = keepJavaBlob(ctx, d, repo.Name, path, got)
		got.Temp.Discard()
		if err != nil {
			return false, bytes, err
		}
		copied = true
	}
	if !haveRecords {
		n, err := importRecords(ctx, d, who, repo.Name, id)
		if err != nil {
			return copied, bytes, err
		}
		copied = copied || n > 0
	}
	return copied, bytes, nil
}
