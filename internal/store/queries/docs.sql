-- Queries of internal/docs. Only that package's owner edits this file.
-- Start every query name with the family, so names never collide across files.

-- name: DocsInsertSite :one
-- The first writer of a version wins. Returns nothing when the row was there.
INSERT INTO docs_site (repository, name, version, file_count, total_bytes, published_at, published_by, source, meta, stored_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
ON CONFLICT (repository, name, version) DO NOTHING
RETURNING *;

-- name: DocsGetSite :one
SELECT * FROM docs_site WHERE repository = $1 AND name = $2 AND version = $3;

-- name: DocsListSiteVersions :many
-- The versions of one site, newest first.
SELECT * FROM docs_site
WHERE repository = $1 AND name = $2
ORDER BY published_at DESC, version COLLATE "C" DESC;

-- name: DocsListAllVersions :many
-- Every version of a repository: by site name, newest first within a site.
SELECT * FROM docs_site
WHERE repository = $1
ORDER BY name COLLATE "C", published_at DESC, version COLLATE "C" DESC;

-- name: DocsInsertFiles :exec
-- All files of one version at once. The arrays have one element per file.
INSERT INTO docs_file (repository, name, version, path, media_type, size_bytes, sha256)
SELECT sqlc.arg(repository), sqlc.arg(name), sqlc.arg(version),
       unnest(sqlc.arg(paths)::text[]), unnest(sqlc.arg(media_types)::text[]),
       unnest(sqlc.arg(sizes)::bigint[]), unnest(sqlc.arg(sha256s)::text[]);

-- name: DocsInsertUnstoredFiles :exec
-- The file list of a version taken from the Java service: no bytes yet.
INSERT INTO docs_file (repository, name, version, path, media_type)
SELECT sqlc.arg(repository), sqlc.arg(name), sqlc.arg(version),
       unnest(sqlc.arg(paths)::text[]), unnest(sqlc.arg(media_types)::text[]);

-- name: DocsInsertStoredFiles :exec
-- The stored_file rows of all files of one published version at once.
INSERT INTO stored_file (path, repository, size_bytes, sha256, content_type, published_by, source)
SELECT unnest(sqlc.arg(paths)::text[]), sqlc.arg(repository),
       unnest(sqlc.arg(sizes)::bigint[]), unnest(sqlc.arg(sha256s)::text[]),
       unnest(sqlc.arg(content_types)::text[]), sqlc.narg(published_by), 'publish';

-- name: DocsListFiles :many
-- The files of one version, in path order (byte order).
SELECT path, media_type, size_bytes, sha256 FROM docs_file
WHERE repository = $1 AND name = $2 AND version = $3
ORDER BY path COLLATE "C";

-- name: DocsGetFile :one
SELECT path, media_type, size_bytes, sha256 FROM docs_file
WHERE repository = $1 AND name = $2 AND version = $3 AND path = $4;

-- name: DocsMarkFileStored :execrows
-- A file's bytes arrived from the Java service.
UPDATE docs_file SET size_bytes = $5, sha256 = $6, media_type = $7
WHERE repository = $1 AND name = $2 AND version = $3 AND path = $4;

-- name: DocsTouchSite :exec
-- Moves accessed_at, at most once an hour per version.
UPDATE docs_site SET accessed_at = sqlc.arg(now)
WHERE repository = $1 AND name = $2 AND version = $3
  AND (accessed_at IS NULL OR accessed_at <= sqlc.arg(now)::timestamptz - INTERVAL '1 hour');

-- name: DocsDeleteStoredFiles :execrows
-- The stored_file rows below one version's directory. Pass the directory
-- with files.Prefix.
DELETE FROM stored_file WHERE repository = $1 AND path LIKE sqlc.arg(prefix)::text || '%';

-- name: DocsDeleteSite :execrows
-- Removes the version; its docs_file rows go with it.
DELETE FROM docs_site WHERE repository = $1 AND name = $2 AND version = $3;

-- name: DocsStoredTotals :many
-- Per version: how many of its files have their bytes here, and the bytes of
-- its distinct files.
SELECT name, version, count(sha256)::bigint AS stored_files,
       coalesce((SELECT sum(s.size_bytes) FROM (SELECT DISTINCT ON (f2.sha256) f2.size_bytes FROM docs_file f2
                 WHERE f2.repository = f.repository AND f2.name = f.name AND f2.version = f.version AND f2.sha256 IS NOT NULL) s), 0)::bigint AS distinct_bytes
FROM docs_file f
WHERE f.repository = $1
GROUP BY f.repository, f.name, f.version;

-- name: DocsCount :one
-- The repository's figures in the repository list: published versions, and
-- the bytes of the distinct files it holds.
SELECT (SELECT count(*) FROM docs_site s WHERE s.repository = $1)::bigint AS versions,
       coalesce((SELECT sum(d.size_bytes) FROM (SELECT DISTINCT ON (f.sha256) f.size_bytes FROM docs_file f
                 WHERE f.repository = $1 AND f.sha256 IS NOT NULL) d), 0)::bigint AS distinct_bytes;
