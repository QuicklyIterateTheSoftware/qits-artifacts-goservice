-- The shared tables: repository and stored_file. Owner: the base
-- (internal/repositories, internal/files). A family adds its queries in its
-- own file, queries/<family>.sql, and gives each a name that starts with the
-- family (MavenArtifactByPath), so two files never define the same name.

-- name: EnsureRepository :one
-- Makes the row unless it is there. Returns nothing when it was there.
INSERT INTO repository (name, type) VALUES ($1, $2)
ON CONFLICT (name) DO NOTHING
RETURNING name, type, created_at;

-- name: GetRepository :one
SELECT name, type, created_at FROM repository WHERE name = $1;

-- name: ListRepositories :many
SELECT name, type, created_at FROM repository ORDER BY name;

-- name: InsertStoredFile :one
-- The first writer of a path wins. Returns nothing when the row was there.
INSERT INTO stored_file (path, repository, size_bytes, sha256, sha1, md5, sha512, content_type, published_by, source, meta)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
ON CONFLICT (path) DO NOTHING
RETURNING *;

-- name: ReplaceStoredFile :one
-- For the few paths a family may overwrite (a Maven -SNAPSHOT file).
INSERT INTO stored_file (path, repository, size_bytes, sha256, sha1, md5, sha512, content_type, published_by, source, meta)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
ON CONFLICT (path) DO UPDATE SET
    size_bytes = EXCLUDED.size_bytes, sha256 = EXCLUDED.sha256, sha1 = EXCLUDED.sha1, md5 = EXCLUDED.md5,
    sha512 = EXCLUDED.sha512, content_type = EXCLUDED.content_type, published_by = EXCLUDED.published_by,
    source = EXCLUDED.source, meta = EXCLUDED.meta, stored_at = now()
RETURNING *;

-- name: GetStoredFile :one
SELECT * FROM stored_file WHERE path = $1;

-- name: LockStoredFile :one
SELECT * FROM stored_file WHERE path = $1 FOR UPDATE;

-- name: DeleteStoredFile :execrows
DELETE FROM stored_file WHERE path = $1;

-- name: ListStoredFilesUnder :many
-- Every file whose path starts with the prefix, in path order. Pass the
-- prefix with its trailing slash and LIKE wildcards escaped (files.Prefix).
SELECT * FROM stored_file
WHERE repository = $1 AND path LIKE sqlc.arg(prefix)::text || '%'
ORDER BY path;

-- name: TouchStoredFile :exec
-- Moves accessed_at, at most once an hour per file.
UPDATE stored_file SET accessed_at = now()
WHERE path = $1 AND (accessed_at IS NULL OR accessed_at <= now() - INTERVAL '1 hour');

-- name: RepositoryFileTotals :many
-- Files and bytes per repository, for the repository list.
SELECT repository, count(*)::bigint AS files, coalesce(sum(size_bytes), 0)::bigint AS bytes
FROM stored_file GROUP BY repository;

-- name: LockPath :exec
-- One writer per path at a time, in both processes, to the end of the
-- transaction: a publish, and the unlink after a delete. Class 3
-- (app.LockClassPath): the path is a client's string.
SELECT pg_advisory_xact_lock(3, hashtext(sqlc.arg(path)::text));
