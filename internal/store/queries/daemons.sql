-- Queries of internal/daemons. Only that package's owner edits this file.
-- Start every query name with the family, so names never collide across files.

-- name: DaemonsInsertBinary :exec
INSERT INTO daemons_binary (repository, name, version, path, sha256, size_bytes, published_at, source)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8);

-- name: DaemonsGetBinary :one
SELECT * FROM daemons_binary WHERE repository = $1 AND name = $2 AND version = $3;

-- name: DaemonsListVersions :many
-- The versions of one daemon, newest first.
SELECT * FROM daemons_binary
WHERE repository = $1 AND name = $2
ORDER BY published_at DESC, version DESC;

-- name: DaemonsTouchBinary :exec
-- Moves accessed_at, at most once an hour per binary.
UPDATE daemons_binary SET accessed_at = sqlc.arg(now)::timestamptz
WHERE repository = $1 AND name = $2 AND version = $3
  AND (accessed_at IS NULL OR accessed_at <= sqlc.arg(now)::timestamptz - INTERVAL '1 hour');

-- name: DaemonsListBinaries :many
-- Every binary of a repository with its file's stored_at, by name, newest first.
SELECT b.*, f.stored_at
FROM daemons_binary b JOIN stored_file f ON f.path = b.path
WHERE b.repository = $1
ORDER BY b.name COLLATE "C", b.published_at DESC, b.version DESC;

-- name: DaemonsCount :one
-- The repository's figures: versions, and the bytes of the distinct contents.
SELECT (SELECT count(*) FROM daemons_binary c WHERE c.repository = $1)::bigint AS items,
       coalesce((SELECT sum(u.size_bytes) FROM (SELECT DISTINCT ON (s.sha256) s.size_bytes FROM daemons_binary s WHERE s.repository = $1) u), 0)::bigint AS bytes;
