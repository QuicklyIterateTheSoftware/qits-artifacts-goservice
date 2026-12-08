-- The shared tables. Every family adds its own tables in its own block of
-- version numbers (AGENTS.md, "Migrations").

-- One row per repository. `type` is the stored key (MAVEN_PACKAGES); the wire
-- form is lower case with dashes (maven-packages). A type never changes.
CREATE TABLE repository (
    name       VARCHAR(255) PRIMARY KEY,
    type       VARCHAR(64)  NOT NULL,
    created_at TIMESTAMPTZ  NOT NULL DEFAULT now()
);

-- One row per file on the volume, outside /data/oci (the OCI engine keeps its
-- own digest store). The row decides: a file is served only when its row
-- exists, and the first writer of a row wins a path. `path` is relative to
-- the volume root, e.g. maven/maven/org/example/lib/1.0/lib-1.0.jar.
CREATE TABLE stored_file (
    path         TEXT         PRIMARY KEY,
    repository   VARCHAR(255) NOT NULL REFERENCES repository (name),
    size_bytes   BIGINT       NOT NULL CHECK (size_bytes >= 0),
    sha256       CHAR(64)     NOT NULL,
    sha1         CHAR(40),
    md5          CHAR(32),
    sha512       CHAR(128),
    content_type TEXT,
    -- When the bytes were first stored. The GC grace window reads it; a
    -- second publish of the same bytes must not move it.
    stored_at    TIMESTAMPTZ  NOT NULL DEFAULT now(),
    -- Last read, written at most once an hour; NULL means never read.
    accessed_at  TIMESTAMPTZ,
    -- The publisher's token subject; NULL for a copy from the Java service.
    published_by TEXT,
    -- How the file came here: 'publish' (a client published it to this
    -- service) or 'upstream' (copied from the Java service on a read).
    source       VARCHAR(16)  NOT NULL DEFAULT 'publish' CHECK (source IN ('publish', 'upstream')),
    -- Key-values about this one file, when a family has no row of its own for them.
    meta         JSONB        NOT NULL DEFAULT '{}'
);

CREATE INDEX stored_file_repository ON stored_file (repository, path text_pattern_ops);
CREATE INDEX stored_file_sha256 ON stored_file (sha256);
