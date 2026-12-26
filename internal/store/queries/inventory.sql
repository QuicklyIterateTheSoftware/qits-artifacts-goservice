-- Queries of internal/inventory. Only that package's owner edits this file.
-- Start every query name with the family, so names never collide across files.

-- name: InventoryFiles :many
-- One page of the files a node mirror may cache, as URL paths without their
-- /artifacts/, in path order after the cursor (keyset paging): every stored
-- file of a maven-packages, npm-packages or go-modules repository, the .info
-- of every published Go version (mod and zip stored), which is served derived
-- from the zip when it was published without one, and every blob of the
-- ci-baselines repository. All but the blobs are read under their volume
-- path; a blob (volume path blobs/<repository>/<aa>/<id>) is put into its URL
-- form here, before the cursor and the order see it. It is chosen by the
-- repository's name because the mirrors cache by that name. Rows and files go
-- together, so this is what the GC left.
SELECT p.path::text AS path FROM (
    SELECT f.path FROM stored_file f
    JOIN repository r ON r.name = f.repository
    WHERE r.type IN ('MAVEN_PACKAGES', 'MAVEN_PROXY', 'NPM_PACKAGES', 'NPM_PROXY', 'GO_MODULES', 'GO_PROXY')
    UNION
    SELECT left(z.path, length(z.path) - length('.zip')) || '.info' FROM gomod_file z
    WHERE z.kind = 'zip' AND EXISTS (
        SELECT 1 FROM gomod_file m
        WHERE m.repository = z.repository AND m.module_path = z.module_path
          AND m.version = z.version AND m.kind = 'mod')
    UNION
    SELECT 'api/repositories/' || b.repository || '/blobs/' || right(b.path, 64) FROM stored_file b
    WHERE b.repository = 'ci-baselines'
) p
WHERE p.path > sqlc.arg(after)::text
ORDER BY p.path
LIMIT sqlc.arg(max_rows);

-- name: InventoryDigests :many
-- One page of the OCI digests this store holds: every manifest, and every
-- config, layer and child manifest a held manifest names (a foreign layer is
-- never held), each once, in digest order after the cursor.
SELECT d.digest::text AS digest FROM (
    SELECT m.digest FROM oci_manifest m
    UNION
    SELECT r.ref_digest FROM oci_manifest_ref r WHERE r.kind <> 'foreign'
) d
WHERE d.digest > sqlc.arg(after)::text
ORDER BY d.digest
LIMIT sqlc.arg(max_rows);
