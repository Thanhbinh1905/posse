-- +goose Up
ALTER TABLE messages ADD COLUMN pause INTEGER NOT NULL DEFAULT 0;

-- The daemon can deliver a message before `posse send` marks it as a pause.
-- +goose StatementBegin
CREATE TRIGGER messages_pause AFTER UPDATE OF status, pause ON messages
WHEN NEW.pause = 1 AND NEW.status = 'delivered' AND (OLD.pause = 0 OR OLD.status <> 'delivered')
BEGIN
    INSERT INTO events(received_at, source, kind, project_id, task_id, pane_id)
    SELECT NEW.delivered_at, 'posse', 'paused', project_id, id, pane_id FROM tasks WHERE id = NEW.task_id;
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER messages_pause;
ALTER TABLE messages DROP COLUMN pause;
