-- name: ListActivity :many
SELECT * FROM activity
WHERE (sqlc.narg('project_id')::uuid IS NULL OR project_id = sqlc.narg('project_id'))
  AND (sqlc.narg('item_id')::uuid IS NULL OR item_id = sqlc.narg('item_id'))
  AND (sqlc.narg('kind')::text IS NULL OR kind = sqlc.narg('kind'))
  AND (sqlc.narg('since')::timestamptz IS NULL OR created_at >= sqlc.narg('since'))
ORDER BY created_at DESC
LIMIT COALESCE(sqlc.narg('lim')::int, 200);

-- name: ListRecentDecisionsByProject :many
SELECT * FROM activity
WHERE project_id = $1 AND kind IN ('decision', 'status_change')
ORDER BY created_at DESC
LIMIT $2;

-- name: CreateActivity :one
INSERT INTO activity (project_id, item_id, kind, actor, body, metadata, confidence, idempotency_key)
VALUES (
    $1,
    sqlc.narg('item_id'),
    COALESCE(sqlc.narg('kind')::text, 'comment'),
    COALESCE(sqlc.narg('actor')::text, ''),
    COALESCE(sqlc.narg('body')::text, ''),
    COALESCE(sqlc.narg('metadata')::jsonb, '{}'),
    COALESCE(sqlc.narg('confidence')::text, 'unspecified'),
    sqlc.narg('idempotency_key')
)
RETURNING *;

-- name: GetActivityByIdempotencyKey :one
-- A log_activity retry key is scoped to the project and the actor (the API
-- key name), matching the unique index from migration 26.
SELECT * FROM activity
WHERE project_id = $1 AND actor = $2 AND idempotency_key = $3;

-- name: ItemHasActivity :one
-- Whether an item already carries an activity of this kind with this exact
-- body; complete_item uses it so a retried call does not log its decision twice.
SELECT EXISTS (
    SELECT 1 FROM activity WHERE item_id = $1 AND kind = $2 AND body = $3
);

-- name: SearchActivity :many
SELECT a.*, ts_rank(a.search, plainto_tsquery('english', sqlc.arg('q'))) AS rank
FROM activity a
WHERE a.search @@ plainto_tsquery('english', sqlc.arg('q'))
  AND (sqlc.narg('project_id')::uuid IS NULL OR a.project_id = sqlc.narg('project_id'))
  AND (sqlc.narg('project_id')::uuid IS NOT NULL OR NOT EXISTS (
        SELECT 1 FROM projects pp WHERE pp.id = a.project_id AND pp.sensitivity = 'private'))
ORDER BY rank DESC
LIMIT COALESCE(sqlc.narg('lim')::int, 50);
