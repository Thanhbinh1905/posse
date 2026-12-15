-- +goose Up
DROP TABLE IF EXISTS merge_queue_entries;
DROP TABLE IF EXISTS task_target_changes;
DROP TABLE IF EXISTS delivery_operations;
DROP TABLE IF EXISTS deliveries;

-- +goose Down
CREATE TABLE IF NOT EXISTS deliveries (
    id INTEGER PRIMARY KEY,
    task_id INTEGER NOT NULL REFERENCES tasks(id),
    repo TEXT NOT NULL DEFAULT '',
    pr_url TEXT NOT NULL CHECK (pr_url <> ''),
    steward TEXT NOT NULL DEFAULT 'lead' CHECK (steward IN ('lead')),
    origin TEXT NOT NULL CHECK (origin IN ('publish', 'legacy')),
    created_at INTEGER NOT NULL,
    UNIQUE (task_id, repo, pr_url)
);
CREATE TABLE IF NOT EXISTS delivery_operations (
    id INTEGER PRIMARY KEY,
    delivery_id INTEGER NOT NULL REFERENCES deliveries(id),
    operation TEXT NOT NULL CHECK (operation IN ('inspect', 'reply', 'refresh', 'rerun', 'executor_policy')),
    actor TEXT NOT NULL CHECK (actor IN ('lead', 'user')),
    actor_pane TEXT NOT NULL DEFAULT '',
    head_sha TEXT NOT NULL DEFAULT '',
    subject TEXT NOT NULL DEFAULT '',
    baseline TEXT NOT NULL DEFAULT '',
    outcome TEXT NOT NULL CHECK (outcome IN ('pending', 'succeeded', 'failed', 'uncertain')),
    detail TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS merge_queue_entries (
    id INTEGER PRIMARY KEY,
    project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    task_id INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    repo TEXT NOT NULL DEFAULT '',
    target_branch TEXT NOT NULL,
    entered_at INTEGER NOT NULL,
    created_at INTEGER NOT NULL,
    dequeued_at INTEGER NOT NULL DEFAULT 0,
    dequeue_reason TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS task_target_changes (
    id INTEGER PRIMARY KEY,
    project_id INTEGER NOT NULL REFERENCES projects(id),
    task_id INTEGER NOT NULL REFERENCES tasks(id),
    repo TEXT NOT NULL DEFAULT '',
    source_task_id INTEGER NOT NULL REFERENCES tasks(id),
    from_branch TEXT NOT NULL,
    to_branch TEXT NOT NULL,
    pr_url TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL CHECK(status IN ('pending', 'complete', 'blocked', 'skipped')),
    error TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    completed_at INTEGER NOT NULL DEFAULT 0,
    UNIQUE(task_id, repo, source_task_id)
);
CREATE INDEX IF NOT EXISTS delivery_operations_subject_idx ON delivery_operations(delivery_id, operation, head_sha, subject);
CREATE UNIQUE INDEX IF NOT EXISTS merge_queue_entries_live_idx ON merge_queue_entries(task_id, repo) WHERE dequeued_at = 0;
CREATE INDEX IF NOT EXISTS merge_queue_entries_target_idx ON merge_queue_entries(project_id, repo, target_branch, dequeued_at);
CREATE INDEX IF NOT EXISTS task_target_changes_pending ON task_target_changes(project_id, status, id);
