-- Queries of internal/explorer. Only that package's owner edits this file.
-- Start every query name with the family, so names never collide across files.

-- name: ExplorerStoredBytes :one
-- The bytes of every stored file outside the OCI store: one sum over
-- stored_file. Each path counts, because each path is a file of its own.
SELECT coalesce(sum(size_bytes), 0)::bigint FROM stored_file;

-- name: ExplorerDistinctBytesUnder :one
-- The bytes of the files below a directory, the same bytes counted once
-- (the Java service's "union over distinct blobs"). Pass the prefix from
-- files.Prefix. One range scan of the index stored_file_repository.
SELECT coalesce(sum(d.size_bytes), 0)::bigint
FROM (SELECT DISTINCT ON (f.sha256) f.size_bytes
      FROM stored_file f
      WHERE f.repository = $1 AND f.path LIKE sqlc.arg(prefix)::text || '%'
      ORDER BY f.sha256) d;
