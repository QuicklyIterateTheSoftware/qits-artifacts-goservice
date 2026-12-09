-- Queries of internal/npm. Only that package's owner edits this file.
-- Start every query name with the family, so names never collide across files.
--
-- Lists are in byte order (COLLATE "C"), so the order does not depend on the
-- database's collation and equals a sort in Go.

-- name: NpmLockPackage :exec
-- One writer per package at a time, in both processes: held to the end of
-- the transaction. Take it before reading what a write depends on. Class 2
-- (app.LockClassNPMPackage): the name is a client's string, and must not
-- reach a lock of the one-key form.
SELECT pg_advisory_xact_lock(2, hashtext(sqlc.arg(repository)::text || '/' || sqlc.arg(package_name)::text));

-- name: NpmGetVersion :one
SELECT v.repository, v.package_name, v.version, v.tarball_path, v.integrity, v.shasum, v.manifest_json, v.created_at,
       f.size_bytes, f.sha256, f.stored_at, f.accessed_at, f.source, f.published_by
FROM npm_version v JOIN stored_file f ON f.path = v.tarball_path
WHERE v.repository = $1 AND v.package_name = $2 AND v.version = $3;

-- name: NpmListVersions :many
SELECT v.repository, v.package_name, v.version, v.tarball_path, v.integrity, v.shasum, v.manifest_json, v.created_at,
       f.size_bytes, f.sha256, f.stored_at, f.accessed_at, f.source, f.published_by
FROM npm_version v JOIN stored_file f ON f.path = v.tarball_path
WHERE v.repository = $1 AND v.package_name = $2
ORDER BY v.version COLLATE "C";

-- name: NpmListRepositoryVersions :many
-- Every version of a repository, without the manifests.
SELECT v.repository, v.package_name, v.version, v.tarball_path, v.integrity, v.shasum, v.created_at,
       f.size_bytes, f.sha256, f.stored_at, f.accessed_at, f.source, f.published_by
FROM npm_version v JOIN stored_file f ON f.path = v.tarball_path
WHERE v.repository = $1
ORDER BY v.package_name COLLATE "C", v.version COLLATE "C";

-- name: NpmGetManifest :one
SELECT manifest_json FROM npm_version WHERE repository = $1 AND package_name = $2 AND version = $3;

-- name: NpmInsertVersion :execrows
-- The first writer wins. No row comes back when the version was there.
INSERT INTO npm_version (repository, package_name, version, tarball_path, integrity, shasum, manifest_json)
VALUES ($1, $2, $3, $4, $5, $6, $7)
ON CONFLICT (repository, package_name, version) DO NOTHING;

-- name: NpmDeleteVersion :execrows
DELETE FROM npm_version WHERE repository = $1 AND package_name = $2 AND version = $3;

-- name: NpmListPackages :many
-- Each package with its number of versions and what its latest tag names.
SELECT v.package_name, count(*)::bigint AS version_count, t.version AS latest
FROM npm_version v
LEFT JOIN npm_dist_tag t ON t.repository = v.repository AND t.package_name = v.package_name AND t.tag = 'latest'
WHERE v.repository = $1
GROUP BY v.package_name, t.version
ORDER BY v.package_name COLLATE "C";

-- name: NpmCountPackages :one
SELECT count(DISTINCT package_name)::bigint FROM npm_version WHERE repository = $1;

-- name: NpmTarballBytes :one
-- The bytes of a repository's tarballs, the same bytes counted once.
SELECT coalesce(sum(d.size_bytes), 0)::bigint
FROM (SELECT DISTINCT ON (f.sha256) f.size_bytes
      FROM npm_version v JOIN stored_file f ON f.path = v.tarball_path
      WHERE v.repository = $1
      ORDER BY f.sha256) d;

-- name: NpmListDistTags :many
SELECT tag, version, updated_at FROM npm_dist_tag
WHERE repository = $1 AND package_name = $2
ORDER BY tag COLLATE "C";

-- name: NpmListRepositoryDistTags :many
SELECT package_name, tag, version, updated_at FROM npm_dist_tag
WHERE repository = $1
ORDER BY package_name COLLATE "C", tag COLLATE "C";

-- name: NpmGetDistTag :one
SELECT version FROM npm_dist_tag WHERE repository = $1 AND package_name = $2 AND tag = $3;

-- name: NpmSetDistTag :exec
INSERT INTO npm_dist_tag (repository, package_name, tag, version) VALUES ($1, $2, $3, $4)
ON CONFLICT (repository, package_name, tag) DO UPDATE SET version = EXCLUDED.version, updated_at = now();

-- name: NpmInsertDistTagIfAbsent :exec
-- For a tag copied from the Java service: a tag set here stays.
INSERT INTO npm_dist_tag (repository, package_name, tag, version) VALUES ($1, $2, $3, $4)
ON CONFLICT (repository, package_name, tag) DO NOTHING;

-- name: NpmTagsNaming :many
-- The tags of a package that name one version.
SELECT tag FROM npm_dist_tag
WHERE repository = $1 AND package_name = $2 AND version = $3
ORDER BY tag COLLATE "C";

-- name: NpmDeleteDistTag :execrows
DELETE FROM npm_dist_tag WHERE repository = $1 AND package_name = $2 AND tag = $3;

-- name: NpmGetTombstone :one
SELECT tarball_sha256, collected_at FROM npm_version_tombstone
WHERE repository = $1 AND package_name = $2 AND version = $3;

-- name: NpmListTombstones :many
SELECT version FROM npm_version_tombstone WHERE repository = $1 AND package_name = $2;

-- name: NpmInsertTombstone :exec
INSERT INTO npm_version_tombstone (repository, package_name, version, tarball_sha256) VALUES ($1, $2, $3, $4)
ON CONFLICT (repository, package_name, version)
DO UPDATE SET tarball_sha256 = EXCLUDED.tarball_sha256, collected_at = now();

-- name: NpmDeleteTombstone :exec
DELETE FROM npm_version_tombstone WHERE repository = $1 AND package_name = $2 AND version = $3;
