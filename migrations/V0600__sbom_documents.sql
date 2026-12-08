-- The SBOM family's table (internal/sbom).

-- One row per stored CycloneDX document, beside its stored_file row. The
-- identity is (repository, package_type, package_name, version); the first
-- writer wins it. Deleting the stored_file row deletes this row too.
CREATE TABLE sbom_document (
    repository   VARCHAR(255) NOT NULL REFERENCES repository (name),
    -- npm, maven, docker, daemon or go.
    package_type VARCHAR(16)  NOT NULL,
    -- maven: groupId:artifactId; npm: the full name; docker: the image name;
    -- daemon: the daemon name; go: the module path below the platform prefix.
    package_name VARCHAR(512) NOT NULL,
    version      VARCHAR(128) NOT NULL,
    -- The file on the volume: sboms/<repository>/<type>/<name>/-/<version>.cdx.json.
    path         TEXT         NOT NULL UNIQUE REFERENCES stored_file (path) ON DELETE CASCADE,
    sha256       VARCHAR(64)  NOT NULL,
    size_bytes   BIGINT       NOT NULL,
    -- The document's own specVersion: 1.4, 1.5 or 1.6.
    spec_version VARCHAR(8)   NOT NULL,
    -- When the document was published. For a copy from the Java service: the
    -- time the Java service recorded.
    created_at   TIMESTAMPTZ  NOT NULL,
    -- Last read, written at most once an hour; NULL means never read.
    accessed_at  TIMESTAMPTZ,
    -- 'publish' or 'upstream' (copied from the Java service).
    source       VARCHAR(16)  NOT NULL DEFAULT 'publish',
    PRIMARY KEY (repository, package_type, package_name, version)
);
