-- The backfill of the migration (internal/backfill, qits-3560): it copies
-- from the old Java service what this store must hold before that service
-- is switched off. The rows are the progress, so a run survives a restart
-- and a deploy: the next process continues it. Drop both tables when
-- internal/upstream goes.

-- One backfill run. Only one runs at a time (app.Lock "backfill:run").
create table backfill_run (
    id          bigint generated always as identity primary key,
    -- running: work is left; stopped: it stopped on an error that a person
    -- must look at (note says why), POST continues it; done: nothing left.
    state       varchar(16) not null,
    -- The pin documents the caller supplied ({"pins":{...}}); null: the
    -- run reads the five pin sources itself.
    pins        jsonb,
    started_at  timestamptz not null,
    updated_at  timestamptz not null,
    finished_at timestamptz,
    -- How many passes over the old store ran. A pass after the first one
    -- finds what the copies of the pass before made necessary (the SBOM
    -- of a copied artifact, a Go module that a copied go.mod requires).
    passes      integer     not null default 0,
    -- Why the last pass did not finish, or what it could not judge.
    note        text        not null default '',
    constraint ck_backfill_run_state check (state in ('running', 'stopped', 'done'))
);

-- One item a run must copy: an identity in the GC's spelling (the GC's
-- repository type, repository and identity), or one blob of a CI
-- repository (identity: its sha256).
create table backfill_item (
    run_id     bigint        not null references backfill_run (id) on delete cascade,
    type       varchar(32)   not null,
    repository varchar(255)  not null,
    identity   varchar(2048) not null,
    -- Why it must be here: the GC's keep sentence.
    rule       text          not null,
    -- pending: still only in the old store; copied: this run copied it;
    -- present: it was here already; failed: the last try failed (error).
    state      varchar(16)   not null,
    bytes      bigint        not null default 0,
    error      text          not null default '',
    attempts   integer       not null default 0,
    updated_at timestamptz   not null,
    primary key (run_id, type, repository, identity),
    constraint ck_backfill_item_state check (state in ('pending', 'copied', 'present', 'failed'))
);

create index ix_backfill_item_state on backfill_item (run_id, state);
