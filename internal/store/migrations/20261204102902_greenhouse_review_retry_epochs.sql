-- +goose Up
CREATE TABLE IF NOT EXISTS greenhouse_review_retry_epochs (
    id INTEGER PRIMARY KEY,
    task_id INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    repo TEXT NOT NULL,
    requested_head TEXT NOT NULL CHECK (length(requested_head) IN (40, 64)),
    retried_at INTEGER NOT NULL,
    failure_count_before INTEGER NOT NULL CHECK (failure_count_before >= 0)
);
CREATE INDEX IF NOT EXISTS greenhouse_review_retry_epochs_lookup_idx ON greenhouse_review_retry_epochs(task_id, repo, requested_head, retried_at);

-- +goose Down
DROP INDEX greenhouse_review_retry_epochs_lookup_idx;
DROP TABLE greenhouse_review_retry_epochs;
