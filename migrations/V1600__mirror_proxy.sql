-- Pull-through caches folded from qits-mirror (qits-4207).
-- Cached immutable files (tarballs, maven artifacts, go module files) and OCI
-- manifests/tags reuse stored_file, maven_file, npm_version, gomod_version,
-- gomod_file, oci_manifest, oci_manifest_ref and oci_tag with source='upstream'.
-- These five tables hold proxy-specific metadata, revalidation state and upstreams.

-- Registered OCI mirror upstreams: one row per OCI_MIRROR repository (hub, quay, redhat).
CREATE TABLE oci_mirror_upstream (
    repository VARCHAR(255) PRIMARY KEY REFERENCES repository (name) ON DELETE CASCADE,
    domain     TEXT         NOT NULL UNIQUE,
    created_at TIMESTAMPTZ  NOT NULL DEFAULT now()
);

-- Freshness of a cached OCI tag check (HEAD Docker-Content-Digest TTL).
CREATE TABLE oci_mirror_tag_check (
    repository VARCHAR(255) NOT NULL REFERENCES repository (name) ON DELETE CASCADE,
    image_name TEXT         NOT NULL,
    tag        VARCHAR(128) NOT NULL,
    checked_at TIMESTAMPTZ  NOT NULL,
    PRIMARY KEY (repository, image_name, tag)
);

-- Cached verbatim upstream npm packuments with ETag and fetch timestamp.
CREATE TABLE npm_proxy_packument (
    repository   VARCHAR(255) NOT NULL REFERENCES repository (name) ON DELETE CASCADE,
    package_name VARCHAR(255) NOT NULL,
    doc          TEXT         NOT NULL,
    etag         TEXT,
    fetched_at   TIMESTAMPTZ  NOT NULL,
    PRIMARY KEY (repository, package_name)
);

-- Cached upstream maven-metadata.xml documents with ETag/Last-Modified and fetch timestamp.
CREATE TABLE maven_proxy_metadata (
    repository    VARCHAR(255) NOT NULL REFERENCES repository (name) ON DELETE CASCADE,
    path          TEXT         NOT NULL,
    doc           TEXT         NOT NULL,
    etag          TEXT,
    last_modified TEXT,
    fetched_at    TIMESTAMPTZ  NOT NULL,
    PRIMARY KEY (repository, path)
);

-- Cached upstream Go proxy mutable documents (@v/list and @latest).
CREATE TABLE go_proxy_document (
    repository    VARCHAR(255)  NOT NULL REFERENCES repository (name) ON DELETE CASCADE,
    module_path   VARCHAR(1024) NOT NULL,
    name          VARCHAR(16)   NOT NULL CHECK (name IN ('list', 'latest')),
    doc           TEXT          NOT NULL,
    etag          TEXT,
    last_modified TEXT,
    fetched_at    TIMESTAMPTZ   NOT NULL,
    PRIMARY KEY (repository, module_path, name)
);
