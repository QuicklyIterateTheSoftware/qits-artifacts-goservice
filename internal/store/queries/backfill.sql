-- Queries of internal/backfill (the migration, qits-3560). Delete this file
-- with internal/upstream.

-- name: BackfillLatestRun :one
SELECT * FROM backfill_run ORDER BY id DESC LIMIT 1;

-- name: BackfillRunningRun :one
-- The run a worker must continue: running, the oldest first.
SELECT * FROM backfill_run WHERE state = 'running' ORDER BY id LIMIT 1;

-- name: BackfillStartRun :one
INSERT INTO backfill_run (state, pins, started_at, updated_at)
VALUES ('running', $1, $2, $2)
RETURNING *;

-- name: BackfillResumeRun :exec
-- POST on a stopped run: it runs again with its items.
UPDATE backfill_run SET state = 'running', note = '', updated_at = $2
WHERE id = $1 AND state = 'stopped';

-- name: BackfillFinishRun :exec
-- finished_at is null unless the run is done.
UPDATE backfill_run SET state = @state::varchar, note = @note::text, updated_at = @updated_at::timestamptz,
    finished_at = sqlc.narg(finished_at)::timestamptz
WHERE id = @id;

-- name: BackfillNotePass :exec
-- A pass ended: count it, and keep what it could not judge.
UPDATE backfill_run SET passes = passes + 1, note = $2, updated_at = $3 WHERE id = $1;

-- name: BackfillAddItem :exec
-- An item a pass found. A known item keeps its state; its rule follows the
-- last pass.
INSERT INTO backfill_item (run_id, type, repository, identity, rule, state, updated_at)
VALUES ($1, $2, $3, $4, $5, 'pending', $6)
ON CONFLICT (run_id, type, repository, identity) DO UPDATE SET rule = excluded.rule;

-- name: BackfillItemsToCopy :many
-- The items a pass still copies: pending ones, and failed ones with tries
-- left.
SELECT * FROM backfill_item
WHERE run_id = $1 AND (state = 'pending' OR (state = 'failed' AND attempts < $2))
ORDER BY type, repository, identity;

-- name: BackfillSetItem :exec
-- The outcome of one try. An item this run copied stays "copied" when a
-- later try finds it here.
UPDATE backfill_item SET
    state = CASE WHEN @state::varchar = 'present' AND state = 'copied' THEN 'copied' ELSE @state::varchar END,
    bytes = bytes + @bytes::bigint, error = @error::text, attempts = attempts + 1, updated_at = @updated_at::timestamptz
WHERE run_id = @run_id AND type = @type AND repository = @repository AND identity = @identity;

-- name: BackfillTotals :many
-- The progress by data: items and bytes per type and state.
SELECT type, state, count(*)::bigint AS items, coalesce(sum(bytes), 0)::bigint AS bytes
FROM backfill_item WHERE run_id = $1
GROUP BY type, state ORDER BY type, state;

-- name: BackfillItemsIn :many
-- The items of one state, at most $3 of them.
SELECT * FROM backfill_item WHERE run_id = $1 AND state = $2
ORDER BY type, repository, identity LIMIT $3;

-- name: BackfillGetItem :one
SELECT * FROM backfill_item WHERE run_id = $1 AND type = $2 AND repository = $3 AND identity = $4;

-- name: BackfillCountItems :one
SELECT count(*)::bigint FROM backfill_item WHERE run_id = $1;

-- name: BackfillRetryFailed :exec
-- POST on a stopped run: its failed items get their tries back.
UPDATE backfill_item SET attempts = 0 WHERE run_id = $1 AND state = 'failed';
