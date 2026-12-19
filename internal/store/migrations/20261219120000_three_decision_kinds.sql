-- +goose Up
UPDATE decisions SET kind = 'merge', options_json = '["approve","decline"]',
    answer = CASE answer WHEN '' THEN '' WHEN 'merge' THEN 'approve' ELSE 'decline' END
    WHERE kind = 'merge_ready';
UPDATE decisions SET kind = 'question' WHERE kind = 'worker_question';
UPDATE decisions SET kind = 'discard', options_json = '["approve","keep"]',
    answer = CASE answer WHEN '' THEN '' WHEN 'discard' THEN 'approve' ELSE 'keep' END
    WHERE kind = 'orphan';
UPDATE decisions SET obsolete_at = CAST(unixepoch('subsec') * 1000 AS INTEGER), obsolete_reason = 'Decision kind was removed'
    WHERE kind NOT IN ('merge', 'discard', 'question', 'workflow_stage') AND answered_at = 0 AND obsolete_at = 0;

-- +goose Down
