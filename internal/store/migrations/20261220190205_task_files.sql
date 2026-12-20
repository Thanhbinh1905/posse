-- +goose Up
CREATE TABLE task_files (
    task_id INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    path TEXT NOT NULL,
    contents BLOB NOT NULL,
    PRIMARY KEY (task_id, path)
);

-- +goose Down
DROP TABLE task_files;
