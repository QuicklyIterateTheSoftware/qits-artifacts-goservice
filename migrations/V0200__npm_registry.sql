-- The npm registry (internal/npm). Tarballs are files on the volume
-- (npm/<repository>/<package>/-/<file>.tgz) with a stored_file row each;
-- these tables hold only metadata.

-- One published version of one package. The row and the tarball's
-- stored_file row are written and deleted in one transaction, so a version
-- always has its file. Size, sha256, stored_at, accessed_at and the
-- publisher are in stored_file: join on tarball_path.
CREATE TABLE npm_version (
    repository    VARCHAR(255) NOT NULL REFERENCES repository (name),
    -- The full name with its scope, the slash not encoded: @scope/name.
    package_name  VARCHAR(255) NOT NULL,
    -- As the client sent it. A publish does not check its form.
    version       VARCHAR(128) NOT NULL,
    -- The link to the file. The foreign key refuses a delete of the file's
    -- row while the version is there: remove a version with npm.Delete.
    tarball_path  TEXT         NOT NULL UNIQUE REFERENCES stored_file (path),
    -- sha512-<base64> and the SHA-1 in hex, both computed from the bytes.
    integrity     VARCHAR(255) NOT NULL,
    shasum        VARCHAR(64)  NOT NULL,
    -- The version's manifest as published, as compact JSON. For a version
    -- copied from the Java service: the version object of its packument.
    manifest_json TEXT         NOT NULL,
    -- When the version was published here (or copied here).
    created_at    TIMESTAMPTZ  NOT NULL DEFAULT now(),
    PRIMARY KEY (repository, package_name, version)
);

-- A dist-tag: the only npm state that changes.
CREATE TABLE npm_dist_tag (
    repository   VARCHAR(255) NOT NULL REFERENCES repository (name),
    package_name VARCHAR(255) NOT NULL,
    tag          VARCHAR(128) NOT NULL,
    version      VARCHAR(128) NOT NULL,
    updated_at   TIMESTAMPTZ  NOT NULL DEFAULT now(),
    PRIMARY KEY (repository, package_name, tag)
);

-- A version that was deleted (GC, purge). It may be published again only
-- with the same tarball bytes. NULL bytes: nothing may be published.
CREATE TABLE npm_version_tombstone (
    repository     VARCHAR(255) NOT NULL REFERENCES repository (name),
    package_name   VARCHAR(255) NOT NULL,
    version        VARCHAR(128) NOT NULL,
    tarball_sha256 CHAR(64),
    collected_at   TIMESTAMPTZ  NOT NULL DEFAULT now(),
    PRIMARY KEY (repository, package_name, version)
);
