-- +goose Up
CREATE TABLE actions (
    id INTEGER PRIMARY KEY,
    project_id INTEGER NOT NULL REFERENCES projects(id),
    task_id INTEGER NOT NULL REFERENCES tasks(id),
    command TEXT NOT NULL,
    kind TEXT GENERATED ALWAYS AS (CASE
        WHEN command IN ('teardown', 'pr-release') THEN 'close'
        WHEN command = 'start' THEN 'launch'
        WHEN command LIKE 'merge%' OR command = 'workspace-merge' THEN 'merge'
        ELSE command END) VIRTUAL,
    state TEXT NOT NULL DEFAULT 'pending' CHECK(state IN ('pending','done','failed','partial')),
    step TEXT NOT NULL,
    owner_pid INTEGER NOT NULL DEFAULT 0,
    owner_boot_id TEXT NOT NULL DEFAULT '',
    owner_start_time TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL DEFAULT (CAST(unixepoch('subsec')*1000 AS INTEGER)),
    updated_at INTEGER NOT NULL,
    finished_at INTEGER NOT NULL DEFAULT 0,
    attempts INTEGER NOT NULL DEFAULT 0,
    payload_json TEXT NOT NULL DEFAULT '{}'
);
INSERT INTO actions(id,project_id,task_id,command,step,owner_pid,owner_boot_id,owner_start_time,updated_at,payload_json)
SELECT id,project_id,task_id,command,step,process_id,process_boot_id,process_start_time,updated_at,payload_json FROM intents;
DROP TABLE intents;
CREATE INDEX actions_pending ON actions(project_id,state,id);
CREATE INDEX actions_task ON actions(task_id,state,id);
ALTER TABLE events ADD COLUMN applied_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE events ADD COLUMN action_id INTEGER REFERENCES actions(id);

DROP TABLE interventions;
DROP TABLE task_recovery;
DROP TABLE task_adoptions;

-- +goose Down
CREATE TABLE intents (
    id INTEGER PRIMARY KEY,
    project_id INTEGER NOT NULL REFERENCES projects(id),
    task_id INTEGER NOT NULL UNIQUE REFERENCES tasks(id),
    command TEXT NOT NULL,
    step TEXT NOT NULL,
    process_id INTEGER NOT NULL DEFAULT 0,
    process_boot_id TEXT NOT NULL DEFAULT '',
    process_start_time TEXT NOT NULL DEFAULT '',
    updated_at INTEGER NOT NULL,
    payload_json TEXT NOT NULL DEFAULT '{}'
);
INSERT INTO intents SELECT id,project_id,task_id,command,step,owner_pid,owner_boot_id,owner_start_time,updated_at,payload_json
FROM actions WHERE state='pending' GROUP BY task_id;
ALTER TABLE events DROP COLUMN action_id;
DROP TABLE actions;
ALTER TABLE events DROP COLUMN applied_at;

CREATE TABLE IF NOT EXISTS interventions (
    id INTEGER PRIMARY KEY,
    project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    task_id INTEGER REFERENCES tasks(id) ON DELETE CASCADE,
    kind TEXT NOT NULL,
    reason TEXT NOT NULL DEFAULT '',
    at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS task_recovery (
    task_id INTEGER PRIMARY KEY REFERENCES tasks(id) ON DELETE CASCADE,
    generation TEXT NOT NULL,
    attempts INTEGER NOT NULL DEFAULT 0,
    next_attempt_at INTEGER NOT NULL DEFAULT 0,
    owner_pid INTEGER NOT NULL DEFAULT 0,
    status TEXT NOT NULL DEFAULT 'pending',
    last_error TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS task_adoptions (
    task_id INTEGER PRIMARY KEY REFERENCES tasks(id),
    source_task_id INTEGER NOT NULL UNIQUE REFERENCES tasks(id),
    repository TEXT NOT NULL,
    branch TEXT NOT NULL,
    pr_url TEXT NOT NULL,
    head_sha TEXT NOT NULL,
    generation INTEGER NOT NULL,
    created_at INTEGER NOT NULL
);
