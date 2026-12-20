-- +goose Up
INSERT INTO task_members(task_id, repo, worktree_path, base_ref, target_branch, landing_mode, state, gated_sha, pr_url, landed_ref, updated_at)
SELECT t.id, p.name, t.worktree_path, t.base_ref, t.target_branch, t.landing_mode,
       CASE WHEN t.landed_ref <> '' THEN 'merged' WHEN t.gated_sha <> '' THEN 'gated' ELSE 'open' END,
       t.gated_sha, t.pr_url, t.landed_ref, t.updated_at
FROM tasks t
JOIN projects p ON p.id = t.project_id
WHERE p.kind = 'repo'
  AND NOT EXISTS (SELECT 1 FROM task_members r WHERE r.task_id = t.id AND r.repo = p.name);

INSERT INTO task_members(task_id, repo, worktree_path, base_ref, target_branch, landing_mode, state, updated_at)
SELECT t.id, json_extract(m.value, '$.name'), '', json_extract(m.value, '$.base'), json_extract(m.value, '$.target'),
       json_extract(m.value, '$.delivery'), 'open', t.updated_at
FROM tasks t
JOIN projects p ON p.id = t.project_id
JOIN json_each(CASE WHEN json_valid(t.plan_json) THEN COALESCE(json_extract(t.plan_json, '$.execution.members'), '[]') ELSE '[]' END) m
WHERE p.kind = 'workspace' AND t.state = 'queued'
  AND NOT EXISTS (SELECT 1 FROM task_members r WHERE r.task_id = t.id AND r.repo = json_extract(m.value, '$.name'));

UPDATE deliveries SET repo=(SELECT p.name FROM projects p WHERE p.id=deliveries.project_id AND p.kind='repo')
WHERE repo='' AND EXISTS (SELECT 1 FROM projects p WHERE p.id=deliveries.project_id AND p.kind='repo');

ALTER TABLE tasks DROP COLUMN landing_mode;
ALTER TABLE tasks DROP COLUMN base_ref;
ALTER TABLE tasks DROP COLUMN target_branch;
ALTER TABLE tasks DROP COLUMN pr_url;
ALTER TABLE tasks DROP COLUMN gated_sha;
ALTER TABLE tasks DROP COLUMN landed_ref;

-- +goose Down
ALTER TABLE tasks ADD COLUMN landing_mode TEXT NOT NULL DEFAULT 'local';
ALTER TABLE tasks ADD COLUMN base_ref TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN target_branch TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN pr_url TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN gated_sha TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN landed_ref TEXT NOT NULL DEFAULT '';

UPDATE tasks SET
    landing_mode = COALESCE((SELECT CASE WHEN COUNT(*) = 1 THEN MIN(landing_mode) WHEN MAX(landing_mode) IN ('pr','greenhouse') THEN 'pr' ELSE 'local' END FROM task_members WHERE task_id=tasks.id), 'local'),
    base_ref = CASE WHEN (SELECT COUNT(*) FROM task_members WHERE task_id=tasks.id) = 1 THEN COALESCE((SELECT base_ref FROM task_members WHERE task_id=tasks.id LIMIT 1), '') ELSE '' END,
    target_branch = CASE WHEN (SELECT COUNT(*) FROM task_members WHERE task_id=tasks.id) = 1 THEN COALESCE((SELECT target_branch FROM task_members WHERE task_id=tasks.id LIMIT 1), '') ELSE '' END,
    pr_url = CASE WHEN (SELECT COUNT(*) FROM task_members WHERE task_id=tasks.id) = 1 THEN COALESCE((SELECT pr_url FROM task_members WHERE task_id=tasks.id LIMIT 1), '') ELSE '' END,
    gated_sha = CASE WHEN (SELECT COUNT(*) FROM task_members WHERE task_id=tasks.id) = 1 THEN COALESCE((SELECT gated_sha FROM task_members WHERE task_id=tasks.id LIMIT 1), '') ELSE '' END,
    landed_ref = CASE WHEN EXISTS (SELECT 1 FROM task_members WHERE task_id=tasks.id AND state NOT IN ('merged','unchanged')) THEN ''
                      ELSE COALESCE((SELECT CASE WHEN COUNT(*) = 1 THEN MAX(landed_ref) ELSE group_concat(repo || '@' || landed_ref, ',') END
                                     FROM task_members WHERE task_id=tasks.id AND state='merged'), '') END;

UPDATE deliveries SET repo=''
WHERE EXISTS (SELECT 1 FROM projects p WHERE p.id=deliveries.project_id AND p.kind='repo');

DELETE FROM task_members
WHERE task_id IN (SELECT t.id FROM tasks t JOIN projects p ON p.id=t.project_id WHERE p.kind='workspace' AND t.state='queued');
DELETE FROM task_members
WHERE EXISTS (SELECT 1 FROM tasks t JOIN projects p ON p.id=t.project_id WHERE t.id=task_members.task_id AND p.kind='repo');
