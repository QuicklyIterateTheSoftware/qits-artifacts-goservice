-- The OCI family's tables (internal/oci).
--
-- The bytes of an image (manifests, configs, layers) are files in CNCF
-- distribution's store under /data/oci. The files are the truth: a manifest
-- or a tag is served when its file is there, with or without a row. These
-- rows hold what the files cannot say: who pushed, when, and when it was
-- last read. internal/oci writes a row after its file and removes a row
-- before its file; a repair at start makes the rows match the files again.
--
-- A name on the wire is <repository>/<image>: `repository` is its first
-- part (a row of type OCI_IMAGES), `image` is the rest. Digests are in the
-- wire form, sha256:<hex>.

-- One row per manifest of one image.
CREATE TABLE oci_manifest (
    repository   VARCHAR(255) NOT NULL REFERENCES repository (name),
    image        TEXT         NOT NULL,
    digest       TEXT         NOT NULL,
    -- Served as Content-Type; tells an index from an image manifest.
    media_type   TEXT         NOT NULL,
    -- The size of the manifest document itself.
    size_bytes   BIGINT       NOT NULL CHECK (size_bytes >= 0),
    -- The document plus its config and layers, each digest counted once.
    -- For an index: the document only; its children have their own rows.
    image_bytes  BIGINT       NOT NULL CHECK (image_bytes >= 0),
    -- When this image first got the manifest. Never moves.
    created_at   TIMESTAMPTZ  NOT NULL,
    -- The last PUT of the manifest (the same bytes may be pushed again).
    pushed_at    TIMESTAMPTZ  NOT NULL,
    -- Last read, written at most once an hour; NULL means never read.
    accessed_at  TIMESTAMPTZ,
    -- The token subject of the CI run that pushed it. NULL: not known (a
    -- copy from the Java service, or a row the repair made from the files).
    published_by TEXT,
    -- 'publish' (pushed to this service), 'upstream' (copied from the Java
    -- service on a read) or 'repair' (found in the store without a row).
    source       VARCHAR(16)  NOT NULL CHECK (source IN ('publish', 'upstream', 'repair')),
    PRIMARY KEY (repository, image, digest)
);

-- What a manifest names: its config, its layers, or (an index) its child
-- manifests. Written once with the manifest row; a manifest never changes.
CREATE TABLE oci_manifest_ref (
    repository VARCHAR(255) NOT NULL,
    image      TEXT         NOT NULL,
    digest     TEXT         NOT NULL,
    position   INTEGER      NOT NULL,
    -- 'config', 'layer', 'manifest' (a child of an index) or 'foreign' (a
    -- layer the registry never holds).
    kind       VARCHAR(16)  NOT NULL CHECK (kind IN ('config', 'layer', 'manifest', 'foreign')),
    ref_digest TEXT         NOT NULL,
    ref_size   BIGINT       NOT NULL,
    media_type TEXT         NOT NULL DEFAULT '',
    PRIMARY KEY (repository, image, digest, position),
    FOREIGN KEY (repository, image, digest) REFERENCES oci_manifest (repository, image, digest) ON DELETE CASCADE
);

CREATE INDEX oci_manifest_ref_target ON oci_manifest_ref (repository, image, ref_digest);

-- One row per tag. A tag may move: the row then names the new digest.
CREATE TABLE oci_tag (
    repository   VARCHAR(255) NOT NULL REFERENCES repository (name),
    image        TEXT         NOT NULL,
    tag          VARCHAR(128) NOT NULL,
    digest       TEXT         NOT NULL,
    -- When the tag last came to name a digest: set on every PUT by tag.
    updated_at   TIMESTAMPTZ  NOT NULL,
    -- Last read by this tag, written at most once an hour.
    accessed_at  TIMESTAMPTZ,
    -- Who moved the tag last. NULL: not known, as for oci_manifest.
    published_by TEXT,
    source       VARCHAR(16)  NOT NULL CHECK (source IN ('publish', 'upstream', 'repair')),
    PRIMARY KEY (repository, image, tag)
);

CREATE INDEX oci_tag_digest ON oci_tag (repository, image, digest);
