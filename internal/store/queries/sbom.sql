-- Queries of internal/sbom. Only that package's owner edits this file.
-- Start every query name with the family, so names never collide across files.

-- name: SbomInsertDocument :exec
INSERT INTO sbom_document (repository, package_type, package_name, version, path, sha256, size_bytes, spec_version, created_at, source)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10);

-- name: SbomGetDocument :one
SELECT * FROM sbom_document
WHERE repository = $1 AND package_type = $2 AND package_name = $3 AND version = $4;

-- name: SbomListVersions :many
-- The documents of one package, newest first.
SELECT * FROM sbom_document
WHERE repository = $1 AND package_type = $2 AND package_name = $3
ORDER BY created_at DESC, version DESC;

-- name: SbomTouchDocument :exec
-- Moves accessed_at, at most once an hour per document.
UPDATE sbom_document SET accessed_at = sqlc.arg(now)::timestamptz
WHERE repository = $1 AND package_type = $2 AND package_name = $3 AND version = $4
  AND (accessed_at IS NULL OR accessed_at <= sqlc.arg(now)::timestamptz - INTERVAL '1 hour');

-- name: SbomListDocuments :many
-- Every document of a repository with its file's stored_at, for the GC.
SELECT d.*, f.stored_at
FROM sbom_document d JOIN stored_file f ON f.path = d.path
WHERE d.repository = $1
ORDER BY d.package_type, d.package_name, d.created_at DESC, d.version DESC;

-- name: SbomCount :one
-- The repository's figures: documents, and the bytes of the distinct contents.
SELECT (SELECT count(*) FROM sbom_document c WHERE c.repository = $1)::bigint AS items,
       coalesce((SELECT sum(u.size_bytes) FROM (SELECT DISTINCT ON (s.sha256) s.size_bytes FROM sbom_document s WHERE s.repository = $1) u), 0)::bigint AS bytes;
