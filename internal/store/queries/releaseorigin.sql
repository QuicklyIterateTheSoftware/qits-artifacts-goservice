-- Queries of internal/releaseorigin. Only that package's owner edits this file.
-- Start every query name with the family, so names never collide across files.

-- name: ReleaseOriginRecord :exec
-- Records one release from an event. On a second event for the same
-- coordinates it fills a column that is still null; it never changes a
-- recorded value, and recorded_at stays the first one.
INSERT INTO release_origin (package_type, package_name, version,
    release_request_qualified_id, repository_name, recorded_at)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (package_type, package_name, version) DO UPDATE SET
    release_request_qualified_id = coalesce(release_origin.release_request_qualified_id,
                                            excluded.release_request_qualified_id),
    repository_name = coalesce(release_origin.repository_name, excluded.repository_name);

-- name: ReleaseOriginCopy :exec
-- Stores one row read from the Java service (temporary, for the migration).
-- A local value wins over Java's; a null column is filled; recorded_at
-- becomes the older of the two, which is Java's first recording.
INSERT INTO release_origin (package_type, package_name, version,
    release_request_qualified_id, repository_name, recorded_at)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (package_type, package_name, version) DO UPDATE SET
    release_request_qualified_id = coalesce(release_origin.release_request_qualified_id,
                                            excluded.release_request_qualified_id),
    repository_name = coalesce(release_origin.repository_name, excluded.repository_name),
    recorded_at = least(release_origin.recorded_at, excluded.recorded_at);

-- name: ReleaseOriginGet :one
SELECT * FROM release_origin
WHERE package_type = $1 AND package_name = $2 AND version = $3;

-- name: ReleaseOriginList :many
-- Every recorded version of one package, the newest recording first.
SELECT * FROM release_origin
WHERE package_type = $1 AND package_name = $2
ORDER BY recorded_at DESC, version DESC;
