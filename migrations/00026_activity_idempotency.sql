-- +goose Up
-- +goose StatementBegin

-- (flightdeck-126) log_activity takes an optional idempotency_key so a client
-- retry after a lost response returns the first row instead of writing a
-- second one. Scoped per project and actor: two agents (or two keys) can use
-- the same key string without colliding. Additive only: the running release
-- never writes the column (its queries name their columns), so this is safe
-- to apply before the new binary starts.
ALTER TABLE activity ADD COLUMN idempotency_key text;
CREATE UNIQUE INDEX activity_idempotency_key_idx
    ON activity (project_id, actor, idempotency_key)
    WHERE idempotency_key IS NOT NULL;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP INDEX IF EXISTS activity_idempotency_key_idx;
ALTER TABLE activity DROP COLUMN IF EXISTS idempotency_key;
-- +goose StatementEnd
