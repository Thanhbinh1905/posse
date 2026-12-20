-- +goose Up
CREATE TABLE projects (
    id INTEGER PRIMARY KEY,
    name TEXT NOT NULL UNIQUE,
    root TEXT NOT NULL UNIQUE,
    kind TEXT NOT NULL DEFAULT 'repo' CHECK (kind IN ('repo', 'workspace', 'directory')),
    default_branch TEXT NOT NULL DEFAULT '',
    project_uuid TEXT NOT NULL DEFAULT '',
    herdr_workspace_id TEXT NOT NULL DEFAULT '',
    lead_pane_id TEXT NOT NULL DEFAULT '',
    lead_label TEXT NOT NULL DEFAULT '',
    lead_absent_since INTEGER NOT NULL DEFAULT 0,
    lead_launches INTEGER NOT NULL DEFAULT 0,
    lead_harness TEXT NOT NULL DEFAULT '',
    lead_session TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'parked', 'missing')),
    down_at INTEGER NOT NULL DEFAULT 0,
    next_seq INTEGER NOT NULL DEFAULT 1 CHECK (next_seq > 0),
    created_at INTEGER NOT NULL,
    last_activity_at INTEGER NOT NULL
);
CREATE UNIQUE INDEX projects_project_uuid_idx ON projects(project_uuid);

CREATE TABLE members (
    id INTEGER PRIMARY KEY,
    project_id INTEGER NOT NULL REFERENCES projects(id),
    name TEXT NOT NULL,
    path TEXT NOT NULL,
    default_branch TEXT NOT NULL,
    origin_host TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'missing')),
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    UNIQUE(project_id, name),
    UNIQUE(project_id, path)
);

CREATE TABLE tasks (
    id INTEGER PRIMARY KEY,
    project_id INTEGER NOT NULL REFERENCES projects(id),
    seq INTEGER NOT NULL,
    type TEXT NOT NULL CHECK (type IN ('change', 'research', 'review')),
    reviews_task_id INTEGER REFERENCES tasks(id),
    title TEXT NOT NULL,
    state TEXT NOT NULL CHECK (state IN ('queued', 'active', 'closed')),
    close_reason TEXT NOT NULL DEFAULT '' CHECK ((state = 'closed') = (close_reason IN ('merged', 'reported', 'discarded'))),
    profile TEXT NOT NULL DEFAULT '',
    harness TEXT NOT NULL DEFAULT '',
    model TEXT NOT NULL DEFAULT '',
    skills_json TEXT NOT NULL DEFAULT '[]',
    dispatch_rule TEXT NOT NULL DEFAULT '',
    landing_mode TEXT NOT NULL,
    autonomy_review TEXT NOT NULL DEFAULT 'ask',
    autonomy_land TEXT NOT NULL DEFAULT 'ask',
    plan_json TEXT NOT NULL DEFAULT '',
    plan_revision INTEGER NOT NULL DEFAULT 0,
    queue_priority INTEGER NOT NULL DEFAULT 0,
    branch TEXT NOT NULL DEFAULT '',
    base_ref TEXT NOT NULL DEFAULT '',
    target_branch TEXT NOT NULL DEFAULT '',
    worktree_path TEXT NOT NULL DEFAULT '',
    herdr_workspace_id TEXT NOT NULL DEFAULT '',
    pane_id TEXT NOT NULL DEFAULT '',
    pane_label TEXT NOT NULL DEFAULT '',
    pane_shell_identity TEXT NOT NULL DEFAULT '',
    short_name TEXT NOT NULL DEFAULT '',
    agent_name TEXT NOT NULL DEFAULT '',
    agent_session TEXT NOT NULL DEFAULT '',
    agent_session_kind TEXT NOT NULL DEFAULT '',
    agent_server_started_at TEXT NOT NULL DEFAULT '',
    agent_status TEXT NOT NULL DEFAULT '',
    agent_status_since INTEGER NOT NULL DEFAULT 0,
    agent_absent_since INTEGER NOT NULL DEFAULT 0,
    idle_since INTEGER NOT NULL DEFAULT 0,
    launches INTEGER NOT NULL DEFAULT 0,
    pr_url TEXT NOT NULL DEFAULT '',
    pr_title TEXT NOT NULL DEFAULT '',
    gated_sha TEXT NOT NULL DEFAULT '',
    landed_ref TEXT NOT NULL DEFAULT '',
    last_output_hash TEXT NOT NULL DEFAULT '',
    last_worktree_hash TEXT NOT NULL DEFAULT '',
    last_progress_at INTEGER NOT NULL DEFAULT 0,
    report_kind TEXT NOT NULL DEFAULT '',
    report_digest TEXT NOT NULL DEFAULT '',
    report_manifest_json TEXT NOT NULL DEFAULT '',
    containment_mode TEXT NOT NULL DEFAULT '',
    containment_path TEXT NOT NULL DEFAULT '',
    containment_marker TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    UNIQUE(project_id, seq)
);
CREATE INDEX tasks_project_state_idx ON tasks(project_id, state);
CREATE INDEX tasks_pane_idx ON tasks(pane_id);
CREATE INDEX tasks_project_pane_label_idx ON tasks(project_id, pane_label, seq);

CREATE TABLE task_members (
    id INTEGER PRIMARY KEY,
    task_id INTEGER NOT NULL REFERENCES tasks(id),
    repo TEXT NOT NULL,
    worktree_path TEXT NOT NULL,
    base_ref TEXT NOT NULL,
    target_branch TEXT NOT NULL DEFAULT '',
    landing_mode TEXT NOT NULL,
    state TEXT NOT NULL DEFAULT 'open' CHECK (state IN ('open', 'unchanged', 'gated', 'merging', 'merged')),
    gated_sha TEXT NOT NULL DEFAULT '',
    pr_url TEXT NOT NULL DEFAULT '',
    landed_ref TEXT NOT NULL DEFAULT '',
    updated_at INTEGER NOT NULL,
    UNIQUE(task_id, repo)
);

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
    state TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'done', 'failed', 'partial')),
    step TEXT NOT NULL,
    owner_pid INTEGER NOT NULL DEFAULT 0,
    owner_boot_id TEXT NOT NULL DEFAULT '',
    owner_start_time TEXT NOT NULL DEFAULT '',
    payload_json TEXT NOT NULL DEFAULT '{}',
    attempts INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL DEFAULT (CAST(unixepoch('subsec') * 1000 AS INTEGER)),
    updated_at INTEGER NOT NULL,
    finished_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX actions_pending ON actions(project_id, state, id);
CREATE INDEX actions_task ON actions(task_id, state, id);

CREATE TABLE events (
    id INTEGER PRIMARY KEY,
    project_id INTEGER REFERENCES projects(id),
    task_id INTEGER REFERENCES tasks(id),
    source TEXT NOT NULL DEFAULT '',
    kind TEXT NOT NULL,
    pane_id TEXT NOT NULL DEFAULT '',
    data_json TEXT NOT NULL DEFAULT '{}',
    action_id INTEGER REFERENCES actions(id),
    applied_at INTEGER NOT NULL DEFAULT 0,
    received_at INTEGER NOT NULL
);
CREATE INDEX events_task_kind ON events(task_id, kind, id);

CREATE TABLE messages (
    id INTEGER PRIMARY KEY,
    task_id INTEGER NOT NULL REFERENCES tasks(id),
    body TEXT NOT NULL,
    status TEXT NOT NULL DEFAULT 'queued' CHECK (status IN ('queued', 'claimed', 'interrupting', 'submitting', 'delivered', 'undeliverable', 'withdrawn', 'abandoned_at_teardown')),
    wait_for_idle INTEGER NOT NULL DEFAULT 1,
    claim_token TEXT NOT NULL DEFAULT '',
    claimed_at INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL,
    delivered_at INTEGER
);
CREATE INDEX messages_queue_idx ON messages(task_id, status, created_at);

-- +goose StatementBegin
CREATE TRIGGER tasks_closed_messages AFTER UPDATE OF state ON tasks
WHEN NEW.state = 'closed'
BEGIN
    UPDATE messages SET status = 'undeliverable', claim_token = '', claimed_at = 0
    WHERE task_id = NEW.id AND status IN ('queued', 'claimed');
END;
-- +goose StatementEnd

CREATE TABLE inbox (
    id INTEGER PRIMARY KEY,
    project_id INTEGER NOT NULL REFERENCES projects(id),
    task_id INTEGER REFERENCES tasks(id),
    kind TEXT NOT NULL,
    summary TEXT NOT NULL,
    data_json TEXT NOT NULL DEFAULT '{}',
    claim_token TEXT NOT NULL DEFAULT '',
    claim_session TEXT NOT NULL DEFAULT '',
    claimed_at INTEGER NOT NULL DEFAULT 0,
    command_notified_at INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL,
    delivered_at INTEGER,
    acked_at INTEGER
);
CREATE INDEX inbox_open_idx ON inbox(project_id, acked_at, delivered_at);
CREATE INDEX inbox_project_id_idx ON inbox(project_id, id);
CREATE INDEX inbox_claim_idx ON inbox(project_id, claim_token, delivered_at, acked_at);
CREATE INDEX inbox_task_kind_idx ON inbox(task_id, kind);
CREATE UNIQUE INDEX inbox_worker_exited_once ON inbox(task_id) WHERE kind = 'worker_exited';
CREATE UNIQUE INDEX inbox_message_delivery_uncertain_once ON inbox(project_id, task_id, json_extract(data_json, '$.message_id')) WHERE kind = 'message_delivery_uncertain';

CREATE TABLE decisions (
    id INTEGER PRIMARY KEY,
    project_id INTEGER NOT NULL REFERENCES projects(id),
    task_id INTEGER NOT NULL REFERENCES tasks(id),
    origin TEXT NOT NULL,
    kind TEXT NOT NULL DEFAULT '',
    question TEXT NOT NULL,
    options_json TEXT NOT NULL,
    task_launches INTEGER NOT NULL DEFAULT 0,
    answer TEXT NOT NULL DEFAULT '',
    user_quote TEXT NOT NULL DEFAULT '',
    answer_actor TEXT NOT NULL DEFAULT 'user' CHECK (answer_actor IN ('user', 'lead', 'autonomy')),
    answer_reason TEXT NOT NULL DEFAULT '',
    obsolete_reason TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    answered_at INTEGER NOT NULL DEFAULT 0,
    obsolete_at INTEGER NOT NULL DEFAULT 0,
    UNIQUE(project_id, origin)
);
CREATE INDEX decisions_project_pending_idx ON decisions(project_id, answered_at, id);
CREATE UNIQUE INDEX decisions_one_pending_recovery_idx ON decisions(task_id) WHERE kind = 'recovery' AND answered_at = 0 AND obsolete_at = 0;

CREATE TABLE deliveries (
    id INTEGER PRIMARY KEY,
    project_id INTEGER NOT NULL REFERENCES projects(id),
    task_id INTEGER NOT NULL REFERENCES tasks(id),
    repo TEXT NOT NULL DEFAULT '',
    pr_url TEXT NOT NULL,
    head_sha TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL DEFAULT '',
    checks TEXT NOT NULL DEFAULT '',
    review TEXT NOT NULL DEFAULT '',
    mergeable TEXT NOT NULL DEFAULT '',
    merge_commit TEXT NOT NULL DEFAULT '',
    observed_at INTEGER NOT NULL,
    confirmed_at INTEGER NOT NULL DEFAULT 0,
    UNIQUE(task_id, repo)
);
