-- +goose Up
DROP TRIGGER IF EXISTS clear_task_dependency_wait;
DROP TABLE IF EXISTS task_dependency_waits;
DROP TABLE IF EXISTS task_budget_usage;
DROP TABLE IF EXISTS budget_crossings;
DROP TABLE IF EXISTS model_error_episodes;

UPDATE decisions SET obsolete_at = unixepoch() * 1000, obsolete_reason = 'Decision kind retired'
WHERE kind IN ('dependency', 'teardown_dependants', 'budget') AND obsolete_at = 0;
UPDATE notices SET acked_at = unixepoch() * 1000
WHERE acked_at IS NULL AND (kind = 'budget_exceeded' OR
    (kind = 'decision_answered' AND json_extract(data_json, '$.decision_id') IN
        (SELECT id FROM decisions WHERE kind IN ('dependency', 'teardown_dependants', 'budget'))));
