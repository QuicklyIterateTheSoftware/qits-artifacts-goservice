-- The daemon family's table (internal/daemons).

-- One row per published daemon binary, beside its stored_file row. A
-- (name, version) is one file and never changes. Deleting the stored_file
-- row deletes this row too.
CREATE TABLE daemons_binary (
    repository   VARCHAR(255) NOT NULL REFERENCES repository (name),
    name         VARCHAR(255) NOT NULL,
    version      VARCHAR(128) NOT NULL,
    -- The file on the volume: daemons/<repository>/<name>/<version>.
    path         TEXT         NOT NULL UNIQUE REFERENCES stored_file (path) ON DELETE CASCADE,
    sha256       VARCHAR(64)  NOT NULL,
    size_bytes   BIGINT       NOT NULL,
    -- When the version was published. "Latest" is the newest of these, so a
    -- copy from the Java service keeps the time the Java service recorded.
    published_at TIMESTAMPTZ  NOT NULL,
    -- Last read, written at most once an hour; NULL means never read.
    accessed_at  TIMESTAMPTZ,
    -- 'publish' or 'upstream' (copied from the Java service).
    source       VARCHAR(16)  NOT NULL DEFAULT 'publish',
    PRIMARY KEY (repository, name, version)
);
