-- The pull-through cache of Hugging Face (internal/huggingface, qits-4723).
-- The files are on the volume (huggingface/<repository>/blobs/...) with a
-- stored_file row each.

-- One commit of a model that something is known of. The rest hangs on it and
-- goes with it.
CREATE TABLE hf_commit (
    repository  VARCHAR(255) NOT NULL REFERENCES repository (name) ON DELETE CASCADE,
    -- <namespace>/<name>
    model       TEXT         NOT NULL,
    commit_id   TEXT         NOT NULL,
    -- Moves at most once an hour, as in stored_file.
    accessed_at TIMESTAMPTZ  NOT NULL,
    PRIMARY KEY (repository, model, commit_id)
);

-- Where a branch or a tag pointed at fetched_at.
CREATE TABLE hf_ref (
    repository VARCHAR(255) NOT NULL,
    model      TEXT         NOT NULL,
    revision   TEXT         NOT NULL,
    commit_id  TEXT         NOT NULL,
    fetched_at TIMESTAMPTZ  NOT NULL,
    PRIMARY KEY (repository, model, revision),
    FOREIGN KEY (repository, model, commit_id) REFERENCES hf_commit (repository, model, commit_id) ON DELETE CASCADE
);

-- An API answer about a commit.
CREATE TABLE hf_document (
    repository VARCHAR(255) NOT NULL,
    model      TEXT         NOT NULL,
    commit_id  TEXT         NOT NULL,
    -- "info", or "tree/<path>?<query>" for one page of a file list.
    name       TEXT         NOT NULL,
    -- gzip of the JSON as it is served.
    body       BYTEA        NOT NULL,
    -- The query of the next page. NULL: this is the last.
    next_query TEXT,
    PRIMARY KEY (repository, model, commit_id, name),
    FOREIGN KEY (repository, model, commit_id) REFERENCES hf_commit (repository, model, commit_id) ON DELETE CASCADE
);

-- A file of a commit that was asked for, its bytes fetched or not.
CREATE TABLE hf_file (
    repository VARCHAR(255) NOT NULL,
    model      TEXT         NOT NULL,
    commit_id  TEXT         NOT NULL,
    path       TEXT         NOT NULL,
    -- The path on the volume, as in stored_file; its last segment is the
    -- digest. Files with the same bytes share it.
    blob       TEXT         NOT NULL,
    size_bytes BIGINT       NOT NULL,
    PRIMARY KEY (repository, model, commit_id, path),
    FOREIGN KEY (repository, model, commit_id) REFERENCES hf_commit (repository, model, commit_id) ON DELETE CASCADE
);
CREATE INDEX hf_file_blob ON hf_file (blob);
