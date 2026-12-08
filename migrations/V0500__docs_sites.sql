-- The docs family's tables (internal/docs).

-- One row per published version of a docs site. A version is published whole
-- or not at all: this row, its docs_file rows and the stored_file rows of its
-- files are written in one transaction.
CREATE TABLE docs_site (
    repository   VARCHAR(255) NOT NULL REFERENCES repository (name),
    -- The site name; it may be scoped and nested: @qits/ui-components.
    name         VARCHAR(600) NOT NULL,
    version      VARCHAR(128) NOT NULL,
    file_count   INTEGER      NOT NULL,
    -- The sum of the file sizes as published (not deduplicated).
    total_bytes  BIGINT       NOT NULL,
    published_at TIMESTAMPTZ  NOT NULL,
    -- Last read of one of its files, written at most once an hour.
    accessed_at  TIMESTAMPTZ,
    -- The publisher's token subject; NULL for a version taken from the Java service.
    published_by TEXT,
    -- 'publish': a client published the bundle here. 'upstream': the version
    -- lives in the Java service; its description and file list were copied,
    -- and each file's bytes are copied when it is first read.
    source       VARCHAR(16)  NOT NULL DEFAULT 'publish' CHECK (source IN ('publish', 'upstream')),
    -- When the row arrived in this store (the service clock sets it, no
    -- default). published_at of a copied version
    -- is the Java service's, so it can be much older.
    stored_at    TIMESTAMPTZ  NOT NULL,
    -- The X-Artifacts-Meta-* values of the publish, as a JSON object of strings.
    meta         JSONB        NOT NULL DEFAULT '{}',
    PRIMARY KEY (repository, name, version)
);

-- One row per file of a version. The file is on the volume at
-- docs/<repository>/<name>/-/<version>/<path>, with a stored_file row.
CREATE TABLE docs_file (
    repository VARCHAR(255) NOT NULL,
    name       VARCHAR(600) NOT NULL,
    version    VARCHAR(128) NOT NULL,
    -- Relative to the version's directory, no leading slash.
    path       TEXT         NOT NULL,
    media_type VARCHAR(128) NOT NULL,
    -- NULL while the bytes are still only in the Java service (a file of an
    -- 'upstream' version that nobody has read yet).
    size_bytes BIGINT,
    sha256     CHAR(64),
    PRIMARY KEY (repository, name, version, path),
    FOREIGN KEY (repository, name, version) REFERENCES docs_site (repository, name, version) ON DELETE CASCADE
);
