-- The apk family's table (internal/apk, qits-4176).

-- One row per published Android package, beside its stored_file row. A
-- (name, version) is one file and never changes. Deleting the stored_file
-- row deletes this row too.
CREATE TABLE apk_file (
    repository         VARCHAR(255) NOT NULL REFERENCES repository (name),
    name               VARCHAR(255) NOT NULL,
    version            VARCHAR(128) NOT NULL,
    -- The file on the volume: apk/<repository>/<name>/<name>-<version>.apk.
    path               TEXT         NOT NULL UNIQUE REFERENCES stored_file (path) ON DELETE CASCADE,
    sha256             VARCHAR(64)  NOT NULL,
    size_bytes         BIGINT       NOT NULL,
    -- The package's versionCode, as the publisher sent it
    -- (X-Artifacts-Apk-Version-Code). The store does not read the APK.
    version_code       BIGINT       NOT NULL,
    -- The SHA-256 of the signing certificate, 64 lower-case hex characters
    -- (X-Artifacts-Apk-Certificate-Sha256).
    certificate_sha256 TEXT         NOT NULL,
    -- When the version was published. "Latest" is the newest of these.
    published_at       TIMESTAMPTZ  NOT NULL,
    -- Last read, written at most once an hour; NULL means never read.
    accessed_at        TIMESTAMPTZ,
    -- 'publish' (the only source today).
    source             VARCHAR(16)  NOT NULL DEFAULT 'publish',
    PRIMARY KEY (repository, name, version)
);

-- The public "latest" reads the newest version of one name.
CREATE INDEX apk_file_latest ON apk_file (repository, name, published_at DESC);
