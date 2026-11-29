-- +goose Up
CREATE TABLE stale_task_snapshots (
    task_id INTEGER PRIMARY KEY REFERENCES tasks(id) ON DELETE CASCADE,
    generation INTEGER NOT NULL DEFAULT 1 CHECK (generation > 0)
);

CREATE TABLE stale_project_snapshots (
    project_id INTEGER PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
    generation INTEGER NOT NULL DEFAULT 1 CHECK (generation > 0)
);

-- +goose Down
DROP TABLE stale_project_snapshots;
DROP TABLE stale_task_snapshots;
