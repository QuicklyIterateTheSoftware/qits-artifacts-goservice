-- The generic blob family's table (internal/blobs): the ci-screenshots,
-- ci-videos and ci-baselines repositories.

-- One row per upload. The bytes are one file per content hash and
-- repository (blobs/<repository>/<aa>/<sha256>, with its stored_file row);
-- two uploads of the same bytes are two records of one file.
CREATE TABLE blobs_record (
    -- Time-ordered (UUIDv7 form), never on the wire. Breaks ties in the list order.
    id          VARCHAR(64)  PRIMARY KEY,
    repository  VARCHAR(255) NOT NULL REFERENCES repository (name),
    -- The SHA-256 of the bytes, lower-case hex: the id on the wire.
    blob_id     VARCHAR(64)  NOT NULL,
    mediatype   VARCHAR(255) NOT NULL,
    size_bytes  BIGINT       NOT NULL CHECK (size_bytes >= 0),
    created_at  TIMESTAMPTZ  NOT NULL,
    -- Last GET or HEAD of the blob, written at most once an hour; NULL = never read.
    accessed_at TIMESTAMPTZ,
    -- 'publish': uploaded to this service. 'upstream': copied from the Java
    -- service's list (blobs.ImportRecords).
    source      VARCHAR(16)  NOT NULL DEFAULT 'publish' CHECK (source IN ('publish', 'upstream')),
    -- The X-Artifacts-Meta-* values plus the server's "mediatype" and "created-at".
    meta        JSONB        NOT NULL DEFAULT '{}'
);

CREATE INDEX blobs_record_list ON blobs_record (repository, created_at DESC, id DESC);
CREATE INDEX blobs_record_blob ON blobs_record (repository, blob_id);
-- A record of the Java service is imported once.
CREATE UNIQUE INDEX blobs_record_upstream ON blobs_record (repository, blob_id, created_at) WHERE source = 'upstream';
