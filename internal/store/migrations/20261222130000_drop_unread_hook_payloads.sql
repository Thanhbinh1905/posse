-- +goose Up
UPDATE events SET data_json = CASE
    WHEN NOT json_valid(data_json) THEN '{}'
    WHEN source = 'codex' AND task_id IS NULL AND json_extract(data_json, '$.session_id') IS NOT NULL
        THEN json_object('session_id', json_extract(data_json, '$.session_id'))
    ELSE '{}' END
WHERE source IN ('claude', 'codex', 'pi', 'opencode', 'herdr')
  AND kind NOT IN ('turn_end', 'usage_limit', 'skill') AND data_json <> '{}';

-- +goose Down
SELECT 1;
