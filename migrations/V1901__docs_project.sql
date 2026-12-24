-- The project of the docs versions published before a publisher sent it
-- (X-Artifacts-Meta-qits.project.slug). A repository name is unique within its
-- project only, so the purge (internal/purge) needs both to know whose version
-- it is, and keeps a version without a project.
--
-- They are all of the project qits: names-proof, the first other project, was
-- created at 2026-12-23T18:24:58Z. A later version without the key stays as it
-- is: its project is not known. On a new installation the table is empty and
-- this changes nothing.
UPDATE docs_site SET meta = meta || '{"qits.project.slug":"qits"}'::jsonb
WHERE published_at < '2026-12-23T18:24:58Z'
  AND meta ->> 'git.repository.name' IS NOT NULL
  AND meta ->> 'qits.project.slug' IS NULL;
