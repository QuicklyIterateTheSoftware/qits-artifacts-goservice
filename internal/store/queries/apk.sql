-- Queries of internal/apk. Only that package's owner edits this file.
-- Start every query name with the family, so names never collide across files.

-- name: ApkInsertFile :exec
INSERT INTO apk_file (repository, name, version, path, sha256, size_bytes, version_code, certificate_sha256, published_at, source)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10);

-- name: ApkGetFile :one
SELECT * FROM apk_file WHERE repository = $1 AND name = $2 AND version = $3;

-- name: ApkLatest :one
-- The newest version of one name, by publish time.
SELECT * FROM apk_file
WHERE repository = $1 AND name = $2
ORDER BY published_at DESC, version DESC
LIMIT 1;

-- name: ApkListVersions :many
-- The versions of one name, newest first.
SELECT * FROM apk_file
WHERE repository = $1 AND name = $2
ORDER BY published_at DESC, version DESC;

-- name: ApkTouchFile :exec
-- Moves accessed_at, at most once an hour per version.
UPDATE apk_file SET accessed_at = sqlc.arg(now)::timestamptz
WHERE repository = $1 AND name = $2 AND version = $3
  AND (accessed_at IS NULL OR accessed_at <= sqlc.arg(now)::timestamptz - INTERVAL '1 hour');

-- name: ApkListFiles :many
-- Every version of a repository with its file's stored_at, by name, newest first.
SELECT a.*, f.stored_at
FROM apk_file a JOIN stored_file f ON f.path = a.path
WHERE a.repository = $1
ORDER BY a.name COLLATE "C", a.published_at DESC, a.version DESC;

-- name: ApkCount :one
-- The repository's figures: versions, and the bytes of the distinct contents.
SELECT (SELECT count(*) FROM apk_file c WHERE c.repository = $1)::bigint AS items,
       coalesce((SELECT sum(u.size_bytes) FROM (SELECT DISTINCT ON (s.sha256) s.size_bytes FROM apk_file s WHERE s.repository = $1) u), 0)::bigint AS bytes;
