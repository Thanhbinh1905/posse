-- +goose Up
ALTER TABLE tasks ADD COLUMN close_reason TEXT NOT NULL DEFAULT '';
UPDATE tasks SET close_reason = CASE
    WHEN landed_ref <> '' OR EXISTS (SELECT 1 FROM transitions WHERE task_id = tasks.id AND from_state = 'merged' AND to_state = 'torn-down') THEN 'merged'
    WHEN EXISTS (SELECT 1 FROM transitions WHERE task_id = tasks.id AND from_state = 'reported' AND to_state = 'torn-down') THEN 'reported'
    ELSE 'discarded' END
    WHERE state = 'torn-down';
INSERT INTO events(received_at, source, name, kind, project_id, task_id, pane_id, data_json)
    SELECT MAX(tr.at), 'posse', 'migration', 'worked', t.project_id, t.id, '', '{}'
    FROM tasks t JOIN transitions tr ON tr.task_id = t.id AND tr.to_state = 'working'
    WHERE t.state NOT IN ('queued', 'torn-down')
    GROUP BY t.id;
UPDATE tasks SET state = CASE state WHEN 'queued' THEN 'queued' WHEN 'torn-down' THEN 'closed' ELSE 'active' END;
UPDATE signals SET verb = 'ask' WHERE verb = 'needs-decision';
UPDATE signals SET verb = 'fail' WHERE verb = 'failed';
DROP TRIGGER IF EXISTS terminalize_queued_messages;
CREATE INDEX signals_task_verb ON signals(task_id, verb, id);
DROP TABLE IF EXISTS completed_rider_busy;
DROP TABLE IF EXISTS transitions;
DROP TABLE IF EXISTS task_turn_tokens;
-- +goose StatementBegin
CREATE TRIGGER tasks_state_insert BEFORE INSERT ON tasks
WHEN NEW.state NOT IN ('queued', 'active', 'closed') OR (NEW.state = 'closed') <> (NEW.close_reason IN ('merged', 'reported', 'discarded'))
BEGIN
    SELECT RAISE(ABORT, 'posse: Task state unknown to this database; restart the Posse daemon on the installed posse');
END;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE TRIGGER tasks_state_update BEFORE UPDATE OF state, close_reason ON tasks
WHEN NEW.state NOT IN ('queued', 'active', 'closed') OR (NEW.state = 'closed') <> (NEW.close_reason IN ('merged', 'reported', 'discarded'))
BEGIN
    SELECT RAISE(ABORT, 'posse: Task state unknown to this database; restart the Posse daemon on the installed posse');
END;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE TRIGGER tasks_closed_messages AFTER UPDATE OF state ON tasks
WHEN NEW.state = 'closed'
BEGIN
    UPDATE messages SET status = 'undeliverable', claim_token = '', claimed_at = 0
    WHERE task_id = NEW.id AND status IN ('queued', 'claimed');
END;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE TRIGGER signals_fail_messages AFTER INSERT ON signals
WHEN NEW.verb = 'fail'
BEGIN
    INSERT INTO notices(project_id, task_id, kind, summary, data_json, created_at)
    SELECT t.project_id, t.id, 'queued_message_undeliverable',
        'Queued messages ' || (
            SELECT group_concat('#' || id, ', ')
            FROM (SELECT id FROM messages WHERE task_id = t.id AND status IN ('queued', 'claimed') ORDER BY id)
        ) || ' can no longer be delivered because t' || t.seq || ' declared fail. Relaunch with `posse relaunch t' || t.seq || '`; the relaunched Worker receives them in its relaunch prompt.',
        '{}', NEW.at
    FROM tasks t
    WHERE t.id = NEW.task_id AND EXISTS (SELECT 1 FROM messages WHERE task_id = t.id AND status IN ('queued', 'claimed'));
    UPDATE messages SET status = 'undeliverable', claim_token = '', claimed_at = 0
    WHERE task_id = NEW.task_id AND status IN ('queued', 'claimed');
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER IF EXISTS signals_fail_messages;
DROP TRIGGER IF EXISTS tasks_closed_messages;
DROP INDEX IF EXISTS signals_task_verb;
DROP TRIGGER IF EXISTS tasks_state_update;
DROP TRIGGER IF EXISTS tasks_state_insert;
CREATE TABLE IF NOT EXISTS task_turn_tokens (
    task_id INTEGER PRIMARY KEY REFERENCES tasks(id) ON DELETE CASCADE,
    token TEXT NOT NULL,
    updated_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS transitions (
    id INTEGER PRIMARY KEY,
    task_id INTEGER NOT NULL REFERENCES tasks(id),
    from_state TEXT NOT NULL,
    to_state TEXT NOT NULL,
    source TEXT NOT NULL,
    note TEXT NOT NULL DEFAULT '',
    at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS completed_rider_busy (
    task_id INTEGER PRIMARY KEY REFERENCES tasks(id),
    transition_id INTEGER NOT NULL REFERENCES transitions(id),
    pane_id TEXT NOT NULL,
    server_started_at TEXT NOT NULL,
    busy_since INTEGER NOT NULL,
    turn_ended INTEGER NOT NULL DEFAULT 0,
    baseline TEXT NOT NULL DEFAULT '',
    resumed INTEGER NOT NULL DEFAULT 0
);
UPDATE signals SET verb = 'failed' WHERE verb = 'fail';
UPDATE signals SET verb = 'needs-decision' WHERE verb = 'ask';
UPDATE tasks SET state = CASE state WHEN 'active' THEN 'working' WHEN 'closed' THEN 'torn-down' ELSE state END;
ALTER TABLE tasks DROP COLUMN close_reason;
-- +goose StatementBegin
CREATE TRIGGER IF NOT EXISTS terminalize_queued_messages
AFTER UPDATE OF state ON tasks
WHEN NEW.state IN ('reported', 'failed', 'lost', 'merged', 'torn-down')
BEGIN
    INSERT INTO notices(project_id, task_id, kind, summary, data_json, created_at)
    SELECT NEW.project_id, NEW.id, 'queued_message_undeliverable',
        'Queued messages ' || (
            SELECT group_concat('#' || id, ', ')
            FROM (SELECT id FROM messages WHERE task_id=NEW.id AND status IN ('queued', 'claimed') ORDER BY id)
        ) || ' can no longer be delivered because t' || NEW.seq || ' entered ' || NEW.state || '. ' ||
        CASE
            WHEN NEW.state IN ('failed', 'lost') THEN 'Relaunch with `posse relaunch t' || NEW.seq || '`; the relaunched Worker receives them in its relaunch prompt.'
            ELSE 'Create a new Change Task, then resend with `posse send <task> <message>`.'
        END,
        '{}', NEW.updated_at
    WHERE EXISTS (SELECT 1 FROM messages WHERE task_id=NEW.id AND status IN ('queued', 'claimed'));

    UPDATE messages
    SET status='undeliverable', claim_token='', claimed_at=0
    WHERE task_id=NEW.id AND status IN ('queued', 'claimed');
END;
-- +goose StatementEnd
