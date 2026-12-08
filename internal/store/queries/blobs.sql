-- Queries of internal/blobs. Only that package's owner edits this file.
-- Start every query name with the family, so names never collide across files.

-- name: BlobsInsertRecord :exec
INSERT INTO blobs_record (id, repository, blob_id, mediatype, size_bytes, created_at, source, meta)
VALUES ($1, $2, $3, $4, $5, $6, 'publish', $7);

-- name: BlobsImportRecord :execrows
-- A record of the Java service. The same record again changes nothing.
INSERT INTO blobs_record (id, repository, blob_id, mediatype, size_bytes, created_at, accessed_at, source, meta)
VALUES ($1, $2, $3, $4, $5, $6, $7, 'upstream', $8)
ON CONFLICT (repository, blob_id, created_at) WHERE source = 'upstream' DO NOTHING;

-- name: BlobsListRecords :many
-- Every record of a repository, newest first, with the file's row when the
-- bytes are here.
SELECT r.id, r.repository, r.blob_id, r.mediatype, r.size_bytes, r.created_at, r.accessed_at, r.source, r.meta,
       f.path AS file_path, f.stored_at AS file_stored_at
FROM blobs_record r
LEFT JOIN stored_file f
       ON f.path = 'blobs/' || r.repository || '/' || left(r.blob_id, 2) || '/' || r.blob_id
WHERE r.repository = $1
ORDER BY r.created_at DESC, r.id DESC;

-- name: BlobsTouchRecords :exec
-- Moves accessed_at of every record of the blob, at most once an hour.
UPDATE blobs_record SET accessed_at = sqlc.arg(now)
WHERE repository = $1 AND blob_id = $2
  AND (accessed_at IS NULL OR accessed_at <= sqlc.arg(now)::timestamptz - INTERVAL '1 hour');

-- name: BlobsCount :one
-- The repository list's figures: the records, and the bytes of the distinct blobs.
SELECT (SELECT count(*) FROM blobs_record c WHERE c.repository = $1)::bigint AS records,
       (SELECT coalesce(sum(d.size_bytes), 0)
          FROM (SELECT DISTINCT b.blob_id, b.size_bytes FROM blobs_record b WHERE b.repository = $1) d)::bigint AS distinct_bytes;

-- name: BlobsDeleteRecords :execrows
DELETE FROM blobs_record WHERE repository = $1 AND blob_id = $2;

-- name: BlobsHashStored :one
-- Whether any file with these bytes is stored, in any repository.
SELECT EXISTS (SELECT 1 FROM stored_file WHERE sha256 = $1)::boolean AS stored;

-- name: BlobsFileAccess :many
-- When each blob file of a repository was last read here.
SELECT sha256, accessed_at FROM stored_file
WHERE repository = $1 AND accessed_at IS NOT NULL;

-- name: BlobsHasUpstreamRecord :one
-- Whether a record of the Java service is here for the blob (blobs.Import).
SELECT EXISTS (SELECT 1 FROM blobs_record
               WHERE repository = $1 AND blob_id = $2 AND source = 'upstream')::boolean AS present;
