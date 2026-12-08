-- The Maven family's tables (internal/maven).

-- One row per stored Maven file, beside its stored_file row. It holds the
-- file's coordinates, so listing an artifact's versions needs no path
-- parsing in SQL. Deleting the stored_file row deletes this row too.
CREATE TABLE maven_file (
    -- The path on the volume: maven/<repository>/<rel_path>.
    path        TEXT         PRIMARY KEY REFERENCES stored_file (path) ON DELETE CASCADE,
    repository  VARCHAR(255) NOT NULL REFERENCES repository (name),
    -- The path inside the repository: <group path>/<artifact>/<version>/<file>.
    rel_path    TEXT         NOT NULL,
    -- The coordinates. NULL when the path is not
    -- <group path>/<artifact>/<version>/<file> with the file starting with
    -- "<artifact>-" (only a file copied from the Java service can be so).
    group_id    TEXT,
    artifact_id TEXT,
    -- The version directory: 1.0.0 or 1.0.1-SNAPSHOT.
    version     TEXT,
    file        TEXT         NOT NULL
);

CREATE UNIQUE INDEX maven_file_rel_path ON maven_file (repository, rel_path text_pattern_ops);
CREATE INDEX maven_file_coordinate ON maven_file (repository, group_id, artifact_id, version);

-- The content hash a publisher claimed for a release (the header
-- X-Artifacts-Content-Hash on the release pom PUT). The first value wins.
CREATE TABLE maven_content_hash (
    repository   VARCHAR(255)  NOT NULL REFERENCES repository (name),
    -- groupId:artifactId
    package_name VARCHAR(1024) NOT NULL,
    version      VARCHAR(128)  NOT NULL,
    -- v<n>:<alg>:<hex>
    value        VARCHAR(160)  NOT NULL,
    created_at   TIMESTAMPTZ   NOT NULL DEFAULT now(),
    PRIMARY KEY (repository, package_name, version)
);
