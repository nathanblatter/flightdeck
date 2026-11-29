-- +goose Up
-- +goose StatementBegin

-- (flightdeck-102) Project lifecycle. Projects get the same kanban an item
-- has: idea -> backlog -> in_progress -> blocked -> done, with paused and
-- archived kept as off-board states. 'active' is retired as a stored value
-- (it becomes in_progress); the application still accepts it as an alias, on
-- writes for in_progress and as a filter for "live" (in_progress or blocked).
-- idea and backlog projects exist without being worked: they stay out of the
-- default cross-project views (global context, next_action, agenda).
--
-- updated_at doubles as the summary-freshness clock, so the relabel must not
-- touch it: the trigger is off for the UPDATE.
ALTER TABLE projects DROP CONSTRAINT IF EXISTS projects_status_check;
ALTER TABLE projects DISABLE TRIGGER projects_set_updated_at;
UPDATE projects SET status = 'in_progress' WHERE status = 'active';
ALTER TABLE projects ENABLE TRIGGER projects_set_updated_at;
ALTER TABLE projects ALTER COLUMN status SET DEFAULT 'in_progress';
ALTER TABLE projects ADD CONSTRAINT projects_status_check
    CHECK (status IN ('idea', 'backlog', 'in_progress', 'blocked', 'paused', 'done', 'archived'));

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE projects DROP CONSTRAINT IF EXISTS projects_status_check;
ALTER TABLE projects DISABLE TRIGGER projects_set_updated_at;
UPDATE projects SET status = 'active' WHERE status IN ('in_progress', 'blocked');
UPDATE projects SET status = 'paused' WHERE status IN ('idea', 'backlog');
ALTER TABLE projects ENABLE TRIGGER projects_set_updated_at;
ALTER TABLE projects ALTER COLUMN status SET DEFAULT 'active';
ALTER TABLE projects ADD CONSTRAINT projects_status_check
    CHECK (status IN ('active', 'paused', 'done', 'archived'));
-- +goose StatementEnd
