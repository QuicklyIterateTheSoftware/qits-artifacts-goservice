-- Queries of internal/blobs. Only that package's owner edits this file.
-- Start every query name with the family, so names never collide across files.

-- name: BlobsInsertRecord :exec
INSERT INTO blobs_record (id, repository, blob_id, mediatype, size_bytes, created_at, source, meta)
VALUES ($1, $2, $3, $4, $5, $6, 'publish', $7);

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

-- name: BlobsUses :many
-- Each distinct blob of a repository with its last-use stamps, by id: a file
-- with or without records, and records without a file.
SELECT coalesce(f.sha256, r.blob_id)::text AS blob_id, coalesce(f.size_bytes, r.size_bytes)::bigint AS size_bytes,
       coalesce(f.path, '')::text AS path, f.stored_at, f.accessed_at AS file_accessed_at,
       r.recorded_at::timestamptz AS recorded_at, r.accessed_at::timestamptz AS record_accessed_at
FROM (SELECT s.path, s.sha256, s.size_bytes, s.stored_at, s.accessed_at FROM stored_file s WHERE s.repository = $1) f
FULL JOIN (SELECT b.blob_id, max(b.size_bytes) AS size_bytes, max(b.created_at) AS recorded_at, max(b.accessed_at) AS accessed_at
             FROM blobs_record b WHERE b.repository = $1 GROUP BY b.blob_id) r ON r.blob_id = f.sha256
ORDER BY 1;

-- name: BlobsRecordUse :one
-- The last-use stamps of one blob's records.
SELECT count(*)::bigint AS records, max(created_at)::timestamptz AS recorded_at, max(accessed_at)::timestamptz AS accessed_at
FROM blobs_record WHERE repository = $1 AND blob_id = $2;

-- name: BlobsFiles :many
-- The files at these paths. By path and not by sha256: other repositories
-- hold rows with the same hash (each docs version of a baseline).
SELECT path, sha256, size_bytes FROM stored_file WHERE path = ANY(sqlc.arg(paths)::text[]);
