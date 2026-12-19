-- +goose Up
DROP TABLE pr_body_markers;
DROP TABLE publish_pre_push_heads;

-- +goose Down
CREATE TABLE IF NOT EXISTS pr_body_markers (
    task_id INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    repo TEXT NOT NULL DEFAULT '',
    pr_url TEXT NOT NULL DEFAULT '',
    marker_token TEXT NOT NULL UNIQUE,
    updated_at INTEGER NOT NULL, validation_digest TEXT NOT NULL DEFAULT '',
    PRIMARY KEY(task_id, repo)
);

CREATE TABLE IF NOT EXISTS publish_pre_push_heads (
    task_id INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    repo TEXT NOT NULL DEFAULT '',
    request_url TEXT NOT NULL DEFAULT '',
    head_sha TEXT NOT NULL,
    recorded_at INTEGER NOT NULL,
    PRIMARY KEY (task_id, repo, request_url, head_sha)
);
