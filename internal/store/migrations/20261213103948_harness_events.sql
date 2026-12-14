-- +goose Up
CREATE TABLE IF NOT EXISTS harness_events (
    id INTEGER PRIMARY KEY,
    received_at INTEGER NOT NULL,
    kind TEXT NOT NULL,
    pane_id TEXT NOT NULL DEFAULT '',
    data_json TEXT NOT NULL DEFAULT '{}',
    source TEXT NOT NULL DEFAULT '',
    name TEXT NOT NULL DEFAULT '',
    project_id INTEGER REFERENCES projects(id),
    task_id INTEGER REFERENCES tasks(id)
);
INSERT INTO harness_events(id, received_at, kind, pane_id, data_json)
    SELECT id, received_at, kind, pane_id, data_json FROM events;
DROP TABLE events;
ALTER TABLE harness_events RENAME TO events;
CREATE INDEX events_task_kind ON events(task_id, kind, id);

-- +goose Down
CREATE TABLE legacy_events (
    id INTEGER PRIMARY KEY,
    received_at INTEGER NOT NULL,
    kind TEXT NOT NULL,
    pane_id TEXT NOT NULL DEFAULT '',
    data_json TEXT NOT NULL DEFAULT '{}'
);
INSERT INTO legacy_events SELECT id, received_at, kind, pane_id, data_json FROM events;
DROP TABLE events;
ALTER TABLE legacy_events RENAME TO events;
