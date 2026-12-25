-- +goose Up
ALTER TABLE messages ADD COLUMN pause INTEGER NOT NULL DEFAULT 0;

-- A Signal can deliver several queued messages at once; a later one ends the pause.
-- +goose StatementBegin
CREATE TRIGGER messages_pause AFTER UPDATE OF status ON messages
WHEN NEW.pause = 1 AND NEW.status = 'delivered' AND OLD.status <> 'delivered'
    AND NOT EXISTS (SELECT 1 FROM messages WHERE task_id = NEW.task_id AND id > NEW.id AND status <> 'withdrawn')
BEGIN
    INSERT INTO events(received_at, source, kind, project_id, task_id, pane_id)
    SELECT NEW.delivered_at, 'posse', 'paused', project_id, id, pane_id FROM tasks WHERE id = NEW.task_id;
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER messages_pause;
ALTER TABLE messages DROP COLUMN pause;
