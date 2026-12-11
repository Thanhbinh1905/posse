-- +goose Up
CREATE TABLE IF NOT EXISTS task_branch_removal_authorizations (
    project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    task_id INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    intent_id INTEGER NOT NULL,
    ref TEXT NOT NULL,
    tip TEXT NOT NULL,
    authorized_at INTEGER NOT NULL,
    PRIMARY KEY (project_id, task_id, ref)
);

-- +goose Down
DROP TABLE task_branch_removal_authorizations;
