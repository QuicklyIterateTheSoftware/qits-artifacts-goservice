-- The repository's id beside the name it had at the release (qits-5162): only
-- the id finds the releases of a repository that was renamed, since another
-- one may have taken the old name. Null: no event has named the id, and the
-- name stays the one of the release. The listener fills a null column and
-- never changes a recorded value.
alter table release_origin add column repository_id varchar(255);

-- The name each renamed repository has since its last rename. The reads show
-- it in place of the recorded name.
create table releaseorigin_rename (
    repository_id varchar(255) not null primary key,
    name          varchar(255) not null,
    -- When the repository was renamed: an older rename does not replace it.
    renamed_at    timestamptz  not null
);
