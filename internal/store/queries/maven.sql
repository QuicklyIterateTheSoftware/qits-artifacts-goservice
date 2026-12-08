-- Queries of internal/maven. Only that package's owner edits this file.
-- Start every query name with the family, so names never collide across files.

-- name: MavenUpsertFile :exec
-- The coordinates of a stored file. Run it in the transaction that writes
-- the stored_file row (files.Publish, files.Replace).
INSERT INTO maven_file (path, repository, rel_path, group_id, artifact_id, version, file)
VALUES ($1, $2, $3, $4, $5, $6, $7)
ON CONFLICT (path) DO UPDATE SET
    group_id = EXCLUDED.group_id, artifact_id = EXCLUDED.artifact_id,
    version = EXCLUDED.version, file = EXCLUDED.file;

-- name: MavenListUnder :many
-- Every file below a directory, for the derived maven-metadata.xml. Pass
-- the directory with its trailing slash and LIKE wildcards escaped
-- (files.Prefix).
SELECT m.rel_path, s.size_bytes, s.stored_at
FROM maven_file m JOIN stored_file s ON s.path = m.path
WHERE m.repository = $1 AND m.rel_path LIKE sqlc.arg(prefix)::text || '%'
ORDER BY m.rel_path;

-- name: MavenListFiles :many
-- Every file of a repository, in path order.
SELECT m.path, m.rel_path, m.group_id, m.artifact_id, m.version, m.file,
       s.size_bytes, s.sha256, s.stored_at, s.accessed_at, s.source
FROM maven_file m JOIN stored_file s ON s.path = m.path
WHERE m.repository = $1
ORDER BY m.rel_path;

-- name: MavenListArtifactFiles :many
-- Every file of one groupId:artifactId, in path order.
SELECT m.path, m.rel_path, m.group_id, m.artifact_id, m.version, m.file,
       s.size_bytes, s.sha256, s.stored_at, s.accessed_at, s.source
FROM maven_file m JOIN stored_file s ON s.path = m.path
WHERE m.repository = $1 AND m.group_id = $2 AND m.artifact_id = $3
ORDER BY m.rel_path;

-- name: MavenLockFiles :many
-- Locks the stored_file rows of the given volume paths and returns the
-- paths that exist. The delete of a coordinate starts with it.
SELECT path FROM stored_file
WHERE repository = $1 AND path = ANY(sqlc.arg(paths)::text[])
ORDER BY path
FOR UPDATE;

-- name: MavenDeleteFiles :execrows
-- Deletes the stored_file rows; the maven_file rows go with them.
DELETE FROM stored_file
WHERE repository = $1 AND path = ANY(sqlc.arg(paths)::text[]);

-- name: MavenRecordContentHash :one
-- The first value wins. Returns nothing when a row was there.
INSERT INTO maven_content_hash (repository, package_name, version, value)
VALUES ($1, $2, $3, $4)
ON CONFLICT (repository, package_name, version) DO NOTHING
RETURNING value;

-- name: MavenGetContentHash :one
SELECT value FROM maven_content_hash
WHERE repository = $1 AND package_name = $2 AND version = $3;

-- name: MavenDeleteContentHash :execrows
DELETE FROM maven_content_hash
WHERE repository = $1 AND package_name = $2 AND version = $3;

-- name: MavenRepositoryTotals :one
-- The repository list's figures: the files, and the bytes of the distinct
-- contents (two files with the same bytes count once).
SELECT
    (SELECT count(*) FROM maven_file f WHERE f.repository = $1)::bigint AS files,
    (SELECT coalesce(sum(d.size_bytes), 0) FROM (
        SELECT DISTINCT s.sha256, s.size_bytes
        FROM maven_file m JOIN stored_file s ON s.path = m.path
        WHERE m.repository = $1) d)::bigint AS bytes;

-- name: MavenListContentHashes :many
SELECT package_name, version, value FROM maven_content_hash
WHERE repository = $1
ORDER BY package_name, version;
