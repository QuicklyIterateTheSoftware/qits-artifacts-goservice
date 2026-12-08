-- Queries of internal/gomod. Only that package's owner edits this file.
-- Start every query name with the family, so names never collide across files.

-- name: GomodEnsureVersion :exec
-- The lock row of a version. A second insert changes nothing.
INSERT INTO gomod_version (repository, module_path, version)
VALUES ($1, $2, $3)
ON CONFLICT DO NOTHING;

-- name: GomodLockVersion :one
-- Takes the version's lock until the transaction ends.
SELECT * FROM gomod_version
WHERE repository = $1 AND module_path = $2 AND version = $3
FOR UPDATE;

-- name: GomodInsertFile :exec
INSERT INTO gomod_file (repository, module_path, version, kind, path, created_at, go_mod_sha256)
VALUES ($1, $2, $3, $4, $5, coalesce(sqlc.narg(created_at)::timestamptz, now()), sqlc.narg(go_mod_sha256));

-- name: GomodFilesOfVersion :many
-- The stored files of one version, at most three.
SELECT f.kind, f.path, f.created_at, f.go_mod_sha256, s.sha256, s.size_bytes, s.stored_at, s.accessed_at, s.source
FROM gomod_file f JOIN stored_file s ON s.path = f.path
WHERE f.repository = $1 AND f.module_path = $2 AND f.version = $3;

-- name: GomodFilesOfModule :many
-- Every stored file of a module, for @v/list and @latest.
SELECT f.version, f.kind, f.path, f.created_at
FROM gomod_file f
WHERE f.repository = $1 AND f.module_path = $2;

-- name: GomodListFiles :many
-- Every stored file of a repository, for the GC and the explorer. The
-- order is by bytes ("C"), so it is the same under every database collation.
SELECT f.module_path, f.version, f.kind, f.path, f.created_at, f.go_mod_sha256,
       s.sha256, s.size_bytes, s.stored_at, s.accessed_at, s.source
FROM gomod_file f JOIN stored_file s ON s.path = f.path
WHERE f.repository = $1
ORDER BY f.module_path COLLATE "C", f.version COLLATE "C", f.kind;

-- name: GomodDeleteVersion :execrows
-- The file rows go with it (ON DELETE CASCADE).
DELETE FROM gomod_version
WHERE repository = $1 AND module_path = $2 AND version = $3;

-- name: GomodCount :one
-- The figures of the repository list: stored files, and their bytes with
-- the same bytes counted once.
SELECT (SELECT count(*) FROM gomod_file f WHERE f.repository = $1)::bigint AS items,
       coalesce((SELECT sum(d.size_bytes) FROM (
           SELECT DISTINCT s.sha256, s.size_bytes
           FROM gomod_file f JOIN stored_file s ON s.path = f.path
           WHERE f.repository = $1) d), 0)::bigint AS size_bytes;
