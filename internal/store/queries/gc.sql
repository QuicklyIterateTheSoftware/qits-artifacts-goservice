-- Queries of the garbage collection (internal/gc). The GC deletes through
-- the families' Go APIs; these queries only serve the orphan sweep, which
-- compares the volume with the stored_file rows.

-- name: GcListRepositoryFiles :many
-- Every file row of one repository: what the volume must hold for it.
SELECT path, size_bytes, sha256 FROM stored_file WHERE repository = $1 ORDER BY path;

-- name: GcClaimPath :one
-- Claims a path that has no row, inside a transaction the caller ALWAYS
-- rolls back. No row comes back when the path has a row. While the claim
-- stands, a publish of the same path waits on the primary key, so the
-- caller may remove a file with no row without racing that publish.
INSERT INTO stored_file (path, repository, size_bytes, sha256)
VALUES ($1, $2, 0, repeat('0', 64))
ON CONFLICT (path) DO NOTHING
RETURNING path;

-- name: GcDatabaseBytes :one
-- The size of the metadata database, for the disk section of a sweep receipt.
SELECT pg_database_size(current_database())::bigint;
