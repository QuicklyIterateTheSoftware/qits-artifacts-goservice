-- Queries of internal/oci. Only that package's owner edits this file.
-- Start every query name with the family, so names never collide across files.

-- name: OciUpsertManifest :exec
-- A manifest was stored. A second push keeps created_at and moves pushed_at.
-- A push sets the publisher; a copy or a repair never overwrites one.
INSERT INTO oci_manifest (repository, image, digest, media_type, size_bytes, image_bytes, created_at, pushed_at, published_by, source)
VALUES ($1, $2, $3, $4, $5, $6, sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz, $7, $8)
ON CONFLICT (repository, image, digest) DO UPDATE SET
    pushed_at    = CASE WHEN EXCLUDED.source = 'publish' THEN EXCLUDED.pushed_at ELSE oci_manifest.pushed_at END,
    published_by = CASE WHEN EXCLUDED.source = 'publish' THEN EXCLUDED.published_by ELSE oci_manifest.published_by END,
    source       = CASE WHEN EXCLUDED.source = 'publish' THEN 'publish' ELSE oci_manifest.source END;

-- name: OciInsertManifestRef :exec
INSERT INTO oci_manifest_ref (repository, image, digest, position, kind, ref_digest, ref_size, media_type)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
ON CONFLICT (repository, image, digest, position) DO NOTHING;

-- name: OciUpsertTag :exec
-- A tag was set. A push always wins. A repair (from the store's own files)
-- corrects the digest. A copy fills a gap or corrects a copy, never a push.
INSERT INTO oci_tag (repository, image, tag, digest, updated_at, published_by, source)
VALUES ($1, $2, $3, $4, sqlc.arg(now)::timestamptz, $5, $6)
ON CONFLICT (repository, image, tag) DO UPDATE SET
    digest       = EXCLUDED.digest,
    updated_at   = EXCLUDED.updated_at,
    published_by = EXCLUDED.published_by,
    source       = EXCLUDED.source
WHERE EXCLUDED.source = 'publish'
   OR (oci_tag.digest <> EXCLUDED.digest AND (EXCLUDED.source <> 'upstream' OR oci_tag.source <> 'publish'));

-- name: OciGetManifest :one
SELECT * FROM oci_manifest WHERE repository = $1 AND image = $2 AND digest = $3;

-- name: OciGetTag :one
SELECT * FROM oci_tag WHERE repository = $1 AND image = $2 AND tag = $3;

-- name: OciDeleteManifest :execrows
DELETE FROM oci_manifest WHERE repository = $1 AND image = $2 AND digest = $3;

-- name: OciDeleteTag :execrows
DELETE FROM oci_tag WHERE repository = $1 AND image = $2 AND tag = $3;

-- name: OciTouchManifest :exec
-- Moves accessed_at, at most once an hour per manifest.
UPDATE oci_manifest SET accessed_at = sqlc.arg(now)::timestamptz
WHERE repository = $1 AND image = $2 AND digest = $3
  AND (accessed_at IS NULL OR accessed_at <= sqlc.arg(now)::timestamptz - INTERVAL '1 hour');

-- name: OciTouchTag :exec
UPDATE oci_tag SET accessed_at = sqlc.arg(now)::timestamptz
WHERE repository = $1 AND image = $2 AND tag = $3
  AND (accessed_at IS NULL OR accessed_at <= sqlc.arg(now)::timestamptz - INTERVAL '1 hour');

-- name: OciListManifests :many
-- The manifests of one image, by digest.
SELECT * FROM oci_manifest WHERE repository = $1 AND image = $2 ORDER BY digest COLLATE "C";

-- name: OciListTags :many
-- The tags of one image, by tag.
SELECT * FROM oci_tag WHERE repository = $1 AND image = $2 ORDER BY tag COLLATE "C";

-- name: OciListRefs :many
-- What the manifests of one image name.
SELECT * FROM oci_manifest_ref WHERE repository = $1 AND image = $2 ORDER BY digest COLLATE "C", position;

-- name: OciListRepositoryManifests :many
-- Every manifest of a repository, by image and digest.
SELECT * FROM oci_manifest WHERE repository = $1 ORDER BY image COLLATE "C", digest COLLATE "C";

-- name: OciListRepositoryTags :many
SELECT * FROM oci_tag WHERE repository = $1 ORDER BY image COLLATE "C", tag COLLATE "C";

-- name: OciListRepositoryRefs :many
SELECT * FROM oci_manifest_ref WHERE repository = $1 ORDER BY image COLLATE "C", digest COLLATE "C", position;

-- name: OciListAllManifests :many
-- Every manifest row, for the repair.
SELECT repository, image, digest FROM oci_manifest;

-- name: OciListAllTags :many
-- Every tag row, for the repair.
SELECT repository, image, tag, digest FROM oci_tag;

-- name: OciParentsOf :many
-- The indexes of an image that name a manifest as their child.
SELECT digest FROM oci_manifest_ref
WHERE repository = $1 AND image = $2 AND ref_digest = $3 AND kind = 'manifest'
ORDER BY digest COLLATE "C";

-- name: OciCountImages :one
-- The images of a repository: the distinct names its manifests have.
SELECT count(DISTINCT image) FROM oci_manifest WHERE repository = $1;

-- name: OciRepositoryBytes :one
-- The bytes a repository's manifests reach, each digest counted once.
SELECT coalesce(sum(u.size_bytes), 0)::bigint FROM (
    SELECT m.digest AS digest, max(m.size_bytes) AS size_bytes
    FROM oci_manifest m WHERE m.repository = $1 GROUP BY m.digest
    UNION ALL
    SELECT r.ref_digest AS digest, max(r.ref_size) AS size_bytes
    FROM oci_manifest_ref r
    WHERE r.repository = $1 AND r.kind IN ('config', 'layer')
      AND NOT EXISTS (SELECT 1 FROM oci_manifest m2 WHERE m2.repository = r.repository AND m2.digest = r.ref_digest)
    GROUP BY r.ref_digest
) u;
