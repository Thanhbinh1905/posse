-- +goose Up
CREATE TABLE IF NOT EXISTS reclaimer_applied_items (
    project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    task_id INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    item_key TEXT NOT NULL,
    applied_at INTEGER NOT NULL,
    PRIMARY KEY (project_id, task_id, item_key)
);

-- +goose Down
DROP TABLE reclaimer_applied_items;
