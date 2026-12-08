-- Queries of internal/contenthash. Only that package's owner edits this file.
-- Start every query name with the family, so names never collide across files.

-- name: ContenthashInsert :execrows
-- The first writer of a version wins. Zero rows: the row was there.
INSERT INTO contenthash_entry (repository, ecosystem, package_name, version, value)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (repository, ecosystem, package_name, version) DO NOTHING;

-- name: ContenthashGet :one
SELECT value FROM contenthash_entry
WHERE repository = $1 AND ecosystem = $2 AND package_name = $3 AND version = $4;

-- name: ContenthashDelete :execrows
DELETE FROM contenthash_entry
WHERE repository = $1 AND ecosystem = $2 AND package_name = $3 AND version = $4;

-- name: ContenthashDeletePackage :execrows
DELETE FROM contenthash_entry
WHERE repository = $1 AND ecosystem = $2 AND package_name = $3;

-- name: ContenthashListPackage :many
-- Every recorded version of one package, for the GC and the explorer.
SELECT version, value, created_at FROM contenthash_entry
WHERE repository = $1 AND ecosystem = $2 AND package_name = $3
ORDER BY version;

-- name: ContenthashListRepository :many
-- Every recorded version of one ecosystem in a repository, for the purge: a
-- row may name a version whose files are gone.
SELECT package_name, version, value FROM contenthash_entry
WHERE repository = $1 AND ecosystem = $2
ORDER BY package_name, version;
