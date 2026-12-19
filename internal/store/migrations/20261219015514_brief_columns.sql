-- +goose Up
UPDATE tasks SET plan_json = (SELECT plan_json FROM task_plan_revisions WHERE task_id=tasks.id ORDER BY revision DESC LIMIT 1)
WHERE plan_json='' AND EXISTS (SELECT 1 FROM task_plan_revisions WHERE task_id=tasks.id);
UPDATE tasks SET plan_revision=coalesce(json_extract(plan_json,'$.revision'),0)
WHERE plan_revision=0 AND json_valid(plan_json);

ALTER TABLE tasks ADD COLUMN members_json TEXT GENERATED ALWAYS AS (CASE WHEN json_valid(plan_json) THEN json_extract(plan_json,'$.execution.members') END) VIRTUAL;
ALTER TABLE tasks ADD COLUMN after_json TEXT GENERATED ALWAYS AS (CASE WHEN json_valid(plan_json) THEN json_extract(plan_json,'$.dependencies') END) VIRTUAL;
ALTER TABLE tasks ADD COLUMN harness TEXT GENERATED ALWAYS AS (CASE WHEN json_valid(plan_json) THEN json_extract(plan_json,'$.launch.profile.kind') END) VIRTUAL;
ALTER TABLE tasks ADD COLUMN model TEXT GENERATED ALWAYS AS (CASE WHEN json_valid(plan_json) THEN json_extract(plan_json,'$.launch.configured_model') END) VIRTUAL;
DROP TABLE task_plan_revisions;
DROP TABLE task_plan_input_migration;

-- +goose Down
ALTER TABLE tasks DROP COLUMN model;
ALTER TABLE tasks DROP COLUMN harness;
ALTER TABLE tasks DROP COLUMN after_json;
ALTER TABLE tasks DROP COLUMN members_json;
CREATE TABLE task_plan_revisions (task_id INTEGER NOT NULL REFERENCES tasks(id), revision INTEGER NOT NULL, plan_json TEXT NOT NULL, PRIMARY KEY(task_id,revision));
INSERT INTO task_plan_revisions SELECT id,plan_revision,plan_json FROM tasks WHERE plan_json<>'';
CREATE TABLE task_plan_input_migration (id INTEGER PRIMARY KEY, completed INTEGER NOT NULL DEFAULT 0, tasks_done INTEGER NOT NULL DEFAULT 0, revisions_done INTEGER NOT NULL DEFAULT 0, task_cursor INTEGER NOT NULL DEFAULT 0, revision_task_cursor INTEGER NOT NULL DEFAULT 0, revision_cursor INTEGER NOT NULL DEFAULT 0);
