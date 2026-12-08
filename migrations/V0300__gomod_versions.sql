-- Go modules (internal/gomod). The bytes are files on the volume, in the
-- GOPROXY layout: go/<repository>/<escaped module>/@v/<escaped version>.{info,mod,zip}.
-- module_path and version hold the real case (decoded), not the "!x" form.

-- One row per version that a publish or a copy from the Java service has
-- touched. It is the lock of the version: every write of one of its files
-- takes it FOR UPDATE, so a .mod and a .zip sent at once see each other.
-- A row here does not mean the version is published.
CREATE TABLE gomod_version (
    repository   VARCHAR(255)  NOT NULL REFERENCES repository (name),
    module_path  VARCHAR(1024) NOT NULL,
    version      VARCHAR(255)  NOT NULL,
    created_at   TIMESTAMPTZ   NOT NULL DEFAULT now(),
    PRIMARY KEY (repository, module_path, version)
);

-- One row per stored file of a version. A version is published (visible)
-- when it has a 'mod' row and a 'zip' row. Size, digest and access time are
-- in stored_file, under the same path.
CREATE TABLE gomod_file (
    repository    VARCHAR(255)  NOT NULL,
    module_path   VARCHAR(1024) NOT NULL,
    version       VARCHAR(255)  NOT NULL,
    kind          VARCHAR(8)    NOT NULL CHECK (kind IN ('info', 'mod', 'zip')),
    path          TEXT          NOT NULL UNIQUE REFERENCES stored_file (path) ON DELETE CASCADE,
    -- When the file was published. For a copy from the Java service: the
    -- time the Java service gave. The zip's value is the Time of the derived .info.
    created_at    TIMESTAMPTZ   NOT NULL DEFAULT now(),
    -- On a zip row: SHA-256 of the zip's root go.mod; NULL when it has none.
    go_mod_sha256 CHAR(64),
    PRIMARY KEY (repository, module_path, version, kind),
    FOREIGN KEY (repository, module_path, version)
        REFERENCES gomod_version (repository, module_path, version) ON DELETE CASCADE
);
