-- Queries of internal/pypi. Only that package's owner edits this file.
-- Start every query name with the family, so names never collide across files.

-- name: PypiGetIndex :one
SELECT body, etag, fetched_at FROM pypi_index WHERE repository = $1 AND project = $2;

-- name: PypiUpsertIndex :exec
INSERT INTO pypi_index (repository, project, body, etag, fetched_at)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (repository, project) DO UPDATE SET
    body       = EXCLUDED.body,
    etag       = EXCLUDED.etag,
    fetched_at = EXCLUDED.fetched_at;

-- name: PypiTouchIndex :exec
UPDATE pypi_index SET fetched_at = $3 WHERE repository = $1 AND project = $2;

-- name: PypiUpsertFiles :exec
-- The files of one index. An empty metadata_sha256 and a size of -1 are
-- unknown. A file that did not change is not written again, and an index
-- never changes the file of another project.
INSERT INTO pypi_file (path, repository, project, sha256, metadata_sha256, size_bytes)
SELECT DISTINCT ON (f.path) f.path, sqlc.arg(repository)::text, sqlc.arg(project)::text,
       f.sha256, nullif(f.metadata_sha256, ''), nullif(f.size_bytes, -1)
FROM (SELECT unnest(sqlc.arg(paths)::text[]) AS path,
             unnest(sqlc.arg(sha256s)::text[]) AS sha256,
             unnest(sqlc.arg(metadata_sha256s)::text[]) AS metadata_sha256,
             unnest(sqlc.arg(sizes)::bigint[]) AS size_bytes) f
ORDER BY f.path
ON CONFLICT (path) DO UPDATE SET
    sha256          = EXCLUDED.sha256,
    metadata_sha256 = EXCLUDED.metadata_sha256,
    size_bytes      = EXCLUDED.size_bytes
WHERE pypi_file.project = EXCLUDED.project
  AND (pypi_file.sha256, pypi_file.metadata_sha256, pypi_file.size_bytes)
      IS DISTINCT FROM (EXCLUDED.sha256, EXCLUDED.metadata_sha256, EXCLUDED.size_bytes);

-- name: PypiGetFile :one
SELECT sha256, metadata_sha256, size_bytes FROM pypi_file WHERE path = $1;

-- name: PypiListStoredFiles :many
-- The files of a repository that were fetched, .metadata files too, with the
-- project whose index named them.
SELECT f.path, f.size_bytes, f.stored_at, f.accessed_at, p.project
FROM stored_file f
LEFT JOIN pypi_file p
       ON p.path = CASE WHEN f.path LIKE '%.metadata' THEN left(f.path, -length('.metadata')) ELSE f.path END
WHERE f.repository = $1
ORDER BY f.path COLLATE "C";

-- name: PypiDeleteOldIndexes :execrows
-- The indexes not fetched since the cutoff, unless one of their files is stored.
DELETE FROM pypi_index i
WHERE i.repository = sqlc.arg(repository) AND i.fetched_at < sqlc.arg(cutoff)
  AND NOT EXISTS (
      SELECT 1 FROM pypi_file p
      JOIN stored_file f ON f.path IN (p.path, p.path || '.metadata')
      WHERE p.repository = i.repository AND p.project = i.project);
