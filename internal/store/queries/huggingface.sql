-- Queries of internal/huggingface. Only that package's owner edits this file.
-- Start every query name with the family, so names never collide across files.

-- name: HfUpsertCommit :exec
INSERT INTO hf_commit (repository, model, commit_id, accessed_at)
VALUES ($1, $2, $3, $4)
ON CONFLICT (repository, model, commit_id) DO UPDATE SET accessed_at = EXCLUDED.accessed_at;

-- name: HfTouchCommit :exec
UPDATE hf_commit SET accessed_at = sqlc.arg(now)::timestamptz
WHERE repository = $1 AND model = $2 AND commit_id = $3
  AND accessed_at < sqlc.arg(now)::timestamptz - interval '1 hour';

-- name: HfGetRef :one
SELECT commit_id, fetched_at FROM hf_ref WHERE repository = $1 AND model = $2 AND revision = $3;

-- name: HfUpsertRef :exec
INSERT INTO hf_ref (repository, model, revision, commit_id, fetched_at)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (repository, model, revision) DO UPDATE SET
    commit_id  = EXCLUDED.commit_id,
    fetched_at = EXCLUDED.fetched_at;

-- name: HfGetDocument :one
SELECT body, next_query FROM hf_document
WHERE repository = $1 AND model = $2 AND commit_id = $3 AND name = $4;

-- name: HfUpsertDocument :exec
INSERT INTO hf_document (repository, model, commit_id, name, body, next_query)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (repository, model, commit_id, name) DO UPDATE SET
    body       = EXCLUDED.body,
    next_query = EXCLUDED.next_query;

-- name: HfGetFile :one
SELECT blob, size_bytes FROM hf_file
WHERE repository = $1 AND model = $2 AND commit_id = $3 AND path = $4;

-- name: HfUpsertFile :exec
INSERT INTO hf_file (repository, model, commit_id, path, blob, size_bytes)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (repository, model, commit_id, path) DO UPDATE SET
    blob       = EXCLUDED.blob,
    size_bytes = EXCLUDED.size_bytes;

-- name: HfListStoredFiles :many
-- The stored files of a repository. A pin is <model>@<commit>.
SELECT f.path, f.size_bytes, f.stored_at, f.accessed_at,
       EXISTS (SELECT 1 FROM hf_file h
               WHERE h.blob = f.path AND h.model || '@' || h.commit_id = ANY (sqlc.arg(pins)::text[])) AS pinned
FROM stored_file f
WHERE f.repository = sqlc.arg(repository)
ORDER BY f.path COLLATE "C";

-- name: HfListModelFiles :many
-- The files of every commit whose bytes are stored.
SELECT h.model, h.commit_id, h.path, f.size_bytes, f.stored_at, f.accessed_at
FROM hf_file h
JOIN stored_file f ON f.path = h.blob
WHERE h.repository = $1
ORDER BY h.model COLLATE "C", h.commit_id, h.path COLLATE "C";

-- name: HfDeleteOldCommits :execrows
-- The commits not read since the cutoff, unless pinned or one of their files is stored.
DELETE FROM hf_commit c
WHERE c.repository = sqlc.arg(repository) AND c.accessed_at < sqlc.arg(cutoff)
  AND c.model || '@' || c.commit_id <> ALL (sqlc.arg(pins)::text[])
  AND NOT EXISTS (
      SELECT 1 FROM hf_file h
      JOIN stored_file f ON f.path = h.blob
      WHERE h.repository = c.repository AND h.model = c.model AND h.commit_id = c.commit_id);
