-- The pull-through cache of PyPI (internal/pypi, qits-4723). The files are on
-- the volume (pypi/<repository>/files/...) with a stored_file row each.

-- One project page, the index of its files.
CREATE TABLE pypi_index (
    repository VARCHAR(255) NOT NULL REFERENCES repository (name) ON DELETE CASCADE,
    -- The normalised name (PEP 503).
    project    TEXT         NOT NULL,
    -- gzip of the page as it is served: JSON (PEP 691), file URLs relative.
    body       BYTEA        NOT NULL,
    -- The upstream's validator.
    etag       TEXT,
    fetched_at TIMESTAMPTZ  NOT NULL,
    PRIMARY KEY (repository, project)
);

-- Every file a stored index named, fetched or not. Only these are served.
CREATE TABLE pypi_file (
    -- The path on the volume, as in stored_file. It has no foreign key: most
    -- files are never fetched.
    path            TEXT         PRIMARY KEY,
    repository      VARCHAR(255) NOT NULL,
    project         TEXT         NOT NULL,
    sha256          CHAR(64)     NOT NULL,
    -- The digest of <path>.metadata (PEP 658). NULL: upstream has none.
    metadata_sha256 CHAR(64),
    -- NULL: upstream does not tell.
    size_bytes      BIGINT,
    FOREIGN KEY (repository, project) REFERENCES pypi_index (repository, project) ON DELETE CASCADE
);
CREATE INDEX pypi_file_project ON pypi_file (repository, project);
