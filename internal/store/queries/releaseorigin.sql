-- Queries of internal/releaseorigin. Only that package's owner edits this file.
-- Start every query name with the family, so names never collide across files.

-- name: ReleaseOriginRecord :exec
-- Records one release from an event. On a second event for the same
-- coordinates it fills a column that is still null; it never changes a
-- recorded value, and recorded_at stays the first one. The project belongs to
-- the repository: it is filled only by an event that names the recorded
-- repository, or that fills the repository too. Otherwise a row could name one
-- project's repository and another project.
INSERT INTO release_origin (package_type, package_name, version,
    release_request_qualified_id, repository_name, project_slug, recorded_at)
VALUES ($1, $2, $3, $4, $5, $6, $7)
ON CONFLICT (package_type, package_name, version) DO UPDATE SET
    release_request_qualified_id = coalesce(release_origin.release_request_qualified_id,
                                            excluded.release_request_qualified_id),
    repository_name = coalesce(release_origin.repository_name, excluded.repository_name),
    project_slug = CASE
        WHEN release_origin.repository_name IS NULL
          OR release_origin.repository_name = excluded.repository_name
        THEN coalesce(release_origin.project_slug, excluded.project_slug)
        ELSE release_origin.project_slug
    END;

-- name: ReleaseOriginGet :one
SELECT * FROM release_origin
WHERE package_type = $1 AND package_name = $2 AND version = $3;

-- name: ReleaseOriginList :many
-- Every recorded version of one package, the newest recording first.
SELECT * FROM release_origin
WHERE package_type = $1 AND package_name = $2
ORDER BY recorded_at DESC, version DESC;
