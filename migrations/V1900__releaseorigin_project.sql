-- The project that released the version, by its slug. A repository name is
-- unique within its project only, so the purge (internal/purge) needs both to
-- know whose version it is. Null: no event has named the project. The purge
-- keeps such a version. The listener fills a null column and never changes a
-- recorded value.
alter table release_origin add column project_slug varchar(255);

-- The rows from before the second project are of the project qits: names-proof,
-- the first other project, was created at 2026-12-23T18:24:58Z, and a row is
-- recorded after its release. Part of these releases are no longer in the
-- qits-events log, so a replay could not fill them. A row that names no
-- repository gets no project: the two are only used together. On a new
-- installation the table is empty and this changes nothing.
update release_origin set project_slug = 'qits'
where recorded_at < '2026-12-23T18:24:58Z' and repository_name is not null;
