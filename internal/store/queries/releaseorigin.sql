-- Queries of internal/releaseorigin. Only that package's owner edits this file.
-- Start every query name with the family, so names never collide across files.

-- name: ReleaseOriginRecord :exec
-- Records one release from an event. On a second event for the same
-- coordinates it fills a column that is still null; it never changes a
-- recorded value, and recorded_at stays the first one. The project and the id
-- belong to the repository: they are filled only by an event that names the
-- recorded repository, or that fills the repository too. Otherwise a row could
-- name one project's repository and another project.
INSERT INTO release_origin (package_type, package_name, version,
    release_request_qualified_id, repository_name, project_slug, repository_id, recorded_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
ON CONFLICT (package_type, package_name, version) DO UPDATE SET
    release_request_qualified_id = coalesce(release_origin.release_request_qualified_id,
                                            excluded.release_request_qualified_id),
    repository_name = coalesce(release_origin.repository_name, excluded.repository_name),
    project_slug = CASE
        WHEN release_origin.repository_name IS NULL
          OR release_origin.repository_name = excluded.repository_name
        THEN coalesce(release_origin.project_slug, excluded.project_slug)
        ELSE release_origin.project_slug
    END,
    repository_id = CASE
        WHEN release_origin.repository_name IS NULL
          OR release_origin.repository_name = excluded.repository_name
        THEN coalesce(release_origin.repository_id, excluded.repository_id)
        ELSE release_origin.repository_id
    END;

-- name: ReleaseOriginRename :exec
-- Keeps the name a repository was given. An event may come twice, late or in
-- another order: the latest rename stays.
INSERT INTO releaseorigin_rename (repository_id, name, renamed_at) VALUES ($1, $2, $3)
ON CONFLICT (repository_id) DO UPDATE SET name = excluded.name, renamed_at = excluded.renamed_at
WHERE releaseorigin_rename.renamed_at <= excluded.renamed_at;

-- name: ReleaseOriginGet :one
-- renamed is the repository's name since a rename, null without one.
SELECT sqlc.embed(o), r.name AS renamed
FROM release_origin o LEFT JOIN releaseorigin_rename r ON r.repository_id = o.repository_id
WHERE o.package_type = $1 AND o.package_name = $2 AND o.version = $3;

-- name: ReleaseOriginList :many
-- Every recorded version of one package, the newest recording first.
SELECT sqlc.embed(o), r.name AS renamed
FROM release_origin o LEFT JOIN releaseorigin_rename r ON r.repository_id = o.repository_id
WHERE o.package_type = $1 AND o.package_name = $2
ORDER BY o.recorded_at DESC, o.version DESC;

-- name: ReleaseOriginListRenamed :many
-- The versions of one package type, or of one package of it, whose repository
-- has another name by now.
SELECT sqlc.embed(o), r.name AS renamed
FROM release_origin o JOIN releaseorigin_rename r ON r.repository_id = o.repository_id
WHERE o.package_type = @package_type AND r.name <> o.repository_name
  AND (o.package_name = sqlc.narg(package_name) OR sqlc.narg(package_name) IS NULL);

-- name: ReleaseOriginNewest :one
-- The release of a package that was recorded last.
SELECT sqlc.embed(o), r.name AS renamed
FROM release_origin o LEFT JOIN releaseorigin_rename r ON r.repository_id = o.repository_id
WHERE o.package_type = $1 AND o.package_name = $2
ORDER BY o.recorded_at DESC, o.version DESC
LIMIT 1;
