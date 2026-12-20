-- +goose Up
INSERT INTO members(project_id, name, path, default_branch, origin_host, status, created_at, updated_at)
SELECT id, name, '.', default_branch, '', 'active', created_at, last_activity_at
FROM projects
WHERE kind = 'repo';

INSERT INTO task_members(task_id, repo, worktree_path, base_ref, target_branch, landing_mode, state, gated_sha, pr_url, landed_ref, updated_at)
SELECT t.id, p.name, t.worktree_path, t.base_ref, t.target_branch, t.landing_mode,
       CASE WHEN t.landed_ref <> '' THEN 'merged' WHEN t.gated_sha <> '' THEN 'gated' ELSE 'open' END,
       t.gated_sha, t.pr_url, t.landed_ref, t.updated_at
FROM tasks t
JOIN projects p ON p.id = t.project_id
WHERE p.kind = 'repo' AND t.state <> 'closed';

ALTER TABLE projects DROP COLUMN default_branch;

-- +goose Down
ALTER TABLE projects ADD COLUMN default_branch TEXT NOT NULL DEFAULT '';
UPDATE projects SET default_branch = COALESCE((SELECT default_branch FROM members WHERE project_id=projects.id AND path='.'), '');

DELETE FROM task_members
WHERE EXISTS (
    SELECT 1 FROM tasks t JOIN projects p ON p.id=t.project_id
    WHERE t.id=task_members.task_id AND p.kind='repo'
);

DELETE FROM members WHERE path = '.' AND project_id IN (SELECT id FROM projects WHERE kind = 'repo');
