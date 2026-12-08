-- The content-hash ledger (internal/contenthash).

-- One row per published version that its publisher claimed a content hash
-- for (the header X-Artifacts-Content-Hash on a Maven release pom, an npm
-- publish or a Go zip). The first value wins and never changes. There is no
-- link to a version row: the family that deletes a version deletes this row.
CREATE TABLE contenthash_entry (
    -- The hosted repository the publish went to: maven, npm or go.
    repository   VARCHAR(255)  NOT NULL REFERENCES repository (name),
    ecosystem    VARCHAR(8)    NOT NULL CHECK (ecosystem IN ('maven', 'npm', 'go')),
    -- maven: groupId:artifactId; npm: the full package name; go: the module path.
    package_name VARCHAR(1024) NOT NULL,
    version      VARCHAR(128)  NOT NULL,
    -- Opaque: v<n>:<alg>:<hex>. The server never computes or checks it.
    value        VARCHAR(160)  NOT NULL,
    created_at   TIMESTAMPTZ   NOT NULL DEFAULT now(),
    PRIMARY KEY (repository, ecosystem, package_name, version)
);
