-- Queries of internal/mirror and the pull-through proxy paths in maven, npm, gomod, oci.
-- Start every query name with Mirror so names never collide across files.

-- name: MirrorListRepositories :many
SELECT name, type, created_at
FROM repository
WHERE type IN ('NPM_PROXY', 'MAVEN_PROXY', 'GO_PROXY', 'OCI_MIRROR', 'PYPI_PROXY', 'HUGGINGFACE_PROXY')
ORDER BY name;

-- name: MirrorUpsertOciUpstream :exec
INSERT INTO oci_mirror_upstream (repository, domain)
VALUES ($1, $2)
ON CONFLICT (repository) DO NOTHING;

-- name: MirrorGetOciUpstream :one
SELECT repository, domain, created_at
FROM oci_mirror_upstream
WHERE repository = $1;

-- name: MirrorListOciUpstreams :many
SELECT u.repository, u.domain, u.created_at,
       count(DISTINCT m.image)::bigint AS cached_images
FROM oci_mirror_upstream u
LEFT JOIN oci_manifest m ON m.repository = u.repository
GROUP BY u.repository, u.domain, u.created_at
ORDER BY u.domain;

-- name: MirrorGetOciTagCheck :one
SELECT checked_at
FROM oci_mirror_tag_check
WHERE repository = $1 AND image_name = $2 AND tag = $3;

-- name: MirrorUpsertOciTagCheck :exec
INSERT INTO oci_mirror_tag_check (repository, image_name, tag, checked_at)
VALUES ($1, $2, $3, $4)
ON CONFLICT (repository, image_name, tag) DO UPDATE SET
    checked_at = EXCLUDED.checked_at;

-- name: MirrorDeleteOciTagCheck :execrows
DELETE FROM oci_mirror_tag_check
WHERE repository = $1 AND image_name = $2 AND tag = $3;

-- name: MirrorGetNpmPackument :one
SELECT repository, package_name, doc, etag, fetched_at
FROM npm_proxy_packument
WHERE repository = $1 AND package_name = $2;

-- name: MirrorUpsertNpmPackument :exec
INSERT INTO npm_proxy_packument (repository, package_name, doc, etag, fetched_at)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (repository, package_name) DO UPDATE SET
    doc        = EXCLUDED.doc,
    etag       = EXCLUDED.etag,
    fetched_at = EXCLUDED.fetched_at;

-- name: MirrorTouchNpmPackument :exec
UPDATE npm_proxy_packument
SET fetched_at = $3,
    etag       = coalesce(sqlc.narg(etag)::text, etag)
WHERE repository = $1 AND package_name = $2;

-- name: MirrorListNpmPackuments :many
SELECT repository, package_name, length(doc)::bigint AS doc_len, fetched_at
FROM npm_proxy_packument
WHERE repository = $1
ORDER BY package_name COLLATE "C";

-- name: MirrorNpmPackumentTotalChars :one
SELECT coalesce(sum(length(doc)), 0)::bigint FROM npm_proxy_packument;

-- name: MirrorDeleteNpmPackument :execrows
DELETE FROM npm_proxy_packument
WHERE repository = $1 AND package_name = $2;

-- name: MirrorGetMavenMetadata :one
SELECT repository, path, doc, etag, last_modified, fetched_at
FROM maven_proxy_metadata
WHERE repository = $1 AND path = $2;

-- name: MirrorUpsertMavenMetadata :exec
INSERT INTO maven_proxy_metadata (repository, path, doc, etag, last_modified, fetched_at)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (repository, path) DO UPDATE SET
    doc           = EXCLUDED.doc,
    etag          = EXCLUDED.etag,
    last_modified = EXCLUDED.last_modified,
    fetched_at    = EXCLUDED.fetched_at;

-- name: MirrorTouchMavenMetadata :exec
UPDATE maven_proxy_metadata
SET fetched_at    = $3,
    etag          = coalesce(sqlc.narg(etag)::text, etag),
    last_modified = coalesce(sqlc.narg(last_modified)::text, last_modified)
WHERE repository = $1 AND path = $2;

-- name: MirrorListMavenMetadata :many
SELECT repository, path, length(doc)::bigint AS doc_len, fetched_at
FROM maven_proxy_metadata
WHERE repository = $1
ORDER BY path;

-- name: MirrorMavenMetadataTotalChars :one
SELECT coalesce(sum(length(doc)), 0)::bigint FROM maven_proxy_metadata;

-- name: MirrorDeleteMavenMetadata :execrows
DELETE FROM maven_proxy_metadata
WHERE repository = $1 AND path = $2;

-- name: MirrorGetGoDocument :one
SELECT repository, module_path, name, doc, etag, last_modified, fetched_at
FROM go_proxy_document
WHERE repository = $1 AND module_path = $2 AND name = $3;

-- name: MirrorUpsertGoDocument :exec
INSERT INTO go_proxy_document (repository, module_path, name, doc, etag, last_modified, fetched_at)
VALUES ($1, $2, $3, $4, $5, $6, $7)
ON CONFLICT (repository, module_path, name) DO UPDATE SET
    doc           = EXCLUDED.doc,
    etag          = EXCLUDED.etag,
    last_modified = EXCLUDED.last_modified,
    fetched_at    = EXCLUDED.fetched_at;

-- name: MirrorTouchGoDocument :exec
UPDATE go_proxy_document
SET fetched_at    = $4,
    etag          = coalesce(sqlc.narg(etag)::text, etag),
    last_modified = coalesce(sqlc.narg(last_modified)::text, last_modified)
WHERE repository = $1 AND module_path = $2 AND name = $3;

-- name: MirrorListGoDocuments :many
SELECT repository, module_path, name, length(doc)::bigint AS doc_len, fetched_at
FROM go_proxy_document
WHERE repository = $1
ORDER BY module_path COLLATE "C", name;

-- name: MirrorDeleteGoDocument :execrows
DELETE FROM go_proxy_document
WHERE repository = $1 AND module_path = $2 AND name = $3;
