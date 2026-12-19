-- +goose Up
INSERT INTO events(project_id, task_id, source, kind, name, data_json, received_at)
SELECT t.project_id, t.id, 'task', s.verb, s.note, s.data_json, s.at
FROM tasks t JOIN signals s ON s.task_id = t.id
WHERE t.state <> 'closed' AND s.verb IN ('done', 'ask', 'fail')
  AND s.id = (SELECT MAX(id) FROM signals WHERE task_id = t.id AND verb = s.verb)
  AND NOT EXISTS (
      SELECT 1 FROM events e
      WHERE e.task_id = t.id AND e.kind = s.verb AND e.received_at = s.at
  )
ORDER BY s.id;
