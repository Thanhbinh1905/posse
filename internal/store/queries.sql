-- name: InsertApproval :exec
INSERT INTO approvals(task_id, action, user_quote, at)
VALUES (?, ?, ?, ?);

-- name: ResourceLeasesByScope :many
SELECT id, resource_type, scope_root, scope_path, owner_project_id,
       COALESCE(owner_task_id, 0), owner, source_key, custody_token, intent_id,
       COALESCE(mount_id, 0), owner_pid, owner_boot_id, owner_start_time, custody, acquired_at
FROM resource_leases WHERE resource_type = ? AND scope_root = ? ORDER BY id;

-- name: ResourceLeaseBySource :one
SELECT id, resource_type, scope_root, scope_path, owner_project_id,
       COALESCE(owner_task_id, 0), owner, source_key, custody_token, intent_id,
       COALESCE(mount_id, 0), owner_pid, owner_boot_id, owner_start_time, custody, acquired_at
FROM resource_leases WHERE source_key = ?;

-- name: ResourceLeasesByProject :many
SELECT id, resource_type, scope_root, scope_path, owner_project_id,
       COALESCE(owner_task_id, 0), owner, source_key, custody_token, intent_id,
       COALESCE(mount_id, 0), owner_pid, owner_boot_id, owner_start_time, custody, acquired_at
FROM resource_leases WHERE owner_project_id = ? ORDER BY id;

-- name: AllResourceLeases :many
SELECT id, resource_type, scope_root, scope_path, owner_project_id,
       COALESCE(owner_task_id, 0), owner, source_key, custody_token, intent_id,
       COALESCE(mount_id, 0), owner_pid, owner_boot_id, owner_start_time, custody, acquired_at
FROM resource_leases ORDER BY id;

-- name: ResourceLeasesByIntent :many
SELECT id, resource_type, scope_root, scope_path, owner_project_id,
       COALESCE(owner_task_id, 0), owner, source_key, custody_token, intent_id,
       COALESCE(mount_id, 0), owner_pid, owner_boot_id, owner_start_time, custody, acquired_at
FROM resource_leases WHERE intent_id = ? ORDER BY id;

-- name: CountResourceLeasesByIntent :one
SELECT COUNT(*) FROM resource_leases WHERE intent_id = ?;

-- name: InsertResourceLease :execresult
INSERT INTO resource_leases(resource_type, scope_root, scope_path, owner_project_id,
    owner_task_id, owner, source_key, custody_token, intent_id, mount_id,
    owner_pid, owner_boot_id, owner_start_time, custody, acquired_at)
VALUES (?, ?, ?, ?, NULLIF(?, 0), ?, ?, ?, ?, NULLIF(?, 0), ?, ?, ?, ?, ?);

-- name: DeleteResourceLease :execresult
DELETE FROM resource_leases WHERE id = ? AND custody_token = ?;

-- name: DeleteResourceLeasesByIntent :exec
DELETE FROM resource_leases WHERE intent_id = ?;

-- name: DeleteResourceLeaseBySandbox :exec
DELETE FROM resource_leases WHERE mount_id = ?;

-- name: MarkResourceLeaseForRecovery :execresult
UPDATE resource_leases SET custody = 'recovery' WHERE id = ? AND custody_token = ? AND custody = 'held';

-- name: SandboxResourceOwners :many
SELECT m.id, m.project_id, p.name, m.n, m.path, m.state,
       COALESCE(m.task_id, 0), COALESCE(t.seq, 0)
FROM mounts m JOIN projects p ON p.id = m.project_id
LEFT JOIN tasks t ON t.id = m.task_id
WHERE m.state != 'idle' ORDER BY m.project_id, m.n;

-- name: ResourceSandboxLeases :many
SELECT id, mount_id FROM resource_leases WHERE mount_id IS NOT NULL ORDER BY id;

-- name: PRBodyMarkerByTaskRepo :one
SELECT pr_url, marker_token FROM pr_body_markers WHERE task_id = ? AND repo = ?;

-- name: PRBodyMarkersByTask :many
SELECT task_id, repo, pr_url, marker_token, updated_at FROM pr_body_markers
WHERE task_id = ? ORDER BY repo;

-- name: UpsertPRBodyMarker :exec
INSERT INTO pr_body_markers(task_id, repo, pr_url, marker_token, updated_at)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT(task_id, repo) DO UPDATE SET
    pr_url = excluded.pr_url,
    marker_token = excluded.marker_token,
    updated_at = excluded.updated_at;

-- name: BindPRBodyMarker :execresult
UPDATE pr_body_markers SET pr_url = ?, updated_at = ?
WHERE task_id = ? AND repo = ? AND marker_token = ? AND (pr_url = '' OR pr_url = ?);

-- name: CountApproval :one
SELECT COUNT(*) FROM approvals WHERE task_id = ? AND action = ?;

-- name: UpdateTaskState :execresult
UPDATE tasks SET state = ?, updated_at = ?,
    last_output_hash = CASE WHEN ? = 'working' THEN '' ELSE last_output_hash END,
    last_worktree_hash = CASE WHEN ? = 'working' THEN '' ELSE last_worktree_hash END,
    last_progress_at = CASE WHEN ? = 'working' THEN 0 ELSE last_progress_at END
WHERE id = ? AND state = ?;

-- name: InsertTransition :exec
INSERT INTO transitions(task_id, from_state, to_state, source, note, at)
VALUES (?, ?, ?, ?, ?, ?);

-- name: TouchProjectForTask :exec
UPDATE projects SET last_activity_at = ? WHERE projects.id = (SELECT project_id FROM tasks WHERE tasks.id = ?);

-- name: InsertTask :execresult
INSERT INTO tasks(
    project_id, seq, type, reviews_task_id, title, pr_title, short_name, state, profile, dispatch_rule,
    landing_mode, autonomy_review, autonomy_land, branch, base_ref, target_branch, worktree_path,
    herdr_workspace_id, pane_id, pane_label, agent_name, agent_session, agent_session_kind, pr_url,
    landed_ref, last_output_hash, last_worktree_hash, last_progress_at,
    agent_absent_since, idle_since, created_at, updated_at, plan_json, report_kind,
    containment_mode, containment_path, containment_marker, pane_shell_identity, workflow_run_id, plan_revision
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: InsertProject :execresult
INSERT INTO projects(name, root, default_branch, status, created_at, last_activity_at, project_uuid)
VALUES (?, ?, ?, 'active', ?, ?, ?);

-- name: SetProjectLead :exec
UPDATE projects SET herdr_workspace_id = ?, lead_pane_id = ?, lead_label = ?,
    lead_absent_since = 0, down_at = 0, status = 'active', last_activity_at = ? WHERE id = ?;

-- name: ClearProjectLead :exec
UPDATE projects SET lead_pane_id = '', lead_label = '', lead_absent_since = 0, status = 'missing' WHERE id = ?;

-- name: MarkProjectDown :exec
UPDATE projects SET down_at = ? WHERE id = ?;

-- name: ClearDownProjectLead :exec
UPDATE projects SET lead_pane_id = '', lead_label = '', lead_absent_since = 0 WHERE id = ? AND down_at != 0;

-- name: InsertLeadStartClaim :execresult
INSERT INTO lead_start_claims(project_id, claimed_at, holder, pid) VALUES (?, ?, ?, ?)
ON CONFLICT(project_id) DO NOTHING;

-- name: ReclaimLeadStartClaim :execresult
UPDATE lead_start_claims SET claimed_at = ?, holder = ?, pid = ?
WHERE project_id = ? AND claimed_at = ? AND holder = ? AND pid = ?;

-- name: LeadStartClaim :one
SELECT claimed_at, holder, pid FROM lead_start_claims WHERE project_id = ?;

-- name: ReleaseLeadStart :exec
DELETE FROM lead_start_claims WHERE project_id = ? AND holder = ? AND pid = ?;

-- name: MoveProject :exec
UPDATE projects SET root = ?, default_branch = ?, status = 'active', last_activity_at = ? WHERE id = ?;

-- name: NextTaskSeq :one
SELECT COALESCE(MAX(seq), 0) + 1 FROM tasks WHERE project_id = ?;

-- name: ActiveWorkerCount :one
SELECT COUNT(*) FROM tasks
WHERE tasks.project_id = sqlc.arg(project_id) AND tasks.id != sqlc.arg(excluded_task_id) AND (
  state IN ('spawning', 'working', 'needs-decision', 'blocked', 'stalled')
  OR type = 'change' AND state IN ('done', 'merging') AND (
    (pane_id != '' AND agent_absent_since = 0) OR EXISTS (
      SELECT 1 FROM mounts WHERE mounts.task_id = tasks.id AND mounts.state IN ('held', 'releasing')
    )
  )
);

-- name: AllocateTaskSequence :one
SELECT COALESCE(MAX(seq), 0) + 1 FROM tasks WHERE project_id = ?;

-- name: AcquireIdleSandbox :execresult
UPDATE mounts SET state = 'held', task_id = ?, acquired_at = ?, released_at = 0
WHERE mounts.id = (
  SELECT candidate.id FROM mounts candidate WHERE candidate.project_id = ? AND candidate.state = 'idle' ORDER BY candidate.n LIMIT 1
) AND mounts.state = 'idle';

-- name: NextSandboxNumber :one
SELECT COALESCE(MAX(n), 0) + 1 FROM mounts WHERE project_id = ?;

-- name: InsertSandbox :execresult
INSERT INTO mounts(project_id, n, path, state, task_id, acquired_at, released_at)
VALUES (?, ?, ?, ?, ?, ?, 0);

-- name: SandboxByTask :one
SELECT * FROM mounts WHERE task_id = ?;

-- name: Sandboxes :many
SELECT * FROM mounts WHERE project_id = ? ORDER BY n;

-- name: ReleaseSandbox :exec
UPDATE mounts SET state = 'idle', task_id = NULL, released_at = ? WHERE id = ? AND task_id = ? AND state = 'held';

-- name: BreakSandbox :exec
UPDATE mounts SET state = 'broken', task_id = NULL, released_at = ? WHERE id = ?;

-- name: DeleteSandbox :execresult
DELETE FROM mounts WHERE id = ? AND project_id = ? AND state IN ('idle', 'broken');

-- name: UpdateTaskSandbox :exec
UPDATE tasks SET mount_id = ?, worktree_path = ?, updated_at = ? WHERE id = ?;

-- name: UpdateTaskWorkspace :exec
UPDATE tasks SET herdr_workspace_id = ?, pane_id = ?, pane_shell_identity = '', updated_at = ? WHERE id = ?;

-- name: SetTaskPaneShellIdentity :exec
UPDATE tasks SET pane_shell_identity = ?, updated_at = ? WHERE id = ?;

-- name: SetTaskContainment :exec
UPDATE tasks SET containment_mode = ?, containment_path = ?, containment_marker = ?, updated_at = ? WHERE id = ?;

-- name: AllocateTaskLaunch :one
UPDATE tasks SET launches = launches + 1, updated_at = ? WHERE id = ? RETURNING launches;

-- name: AllocateLeadLaunch :one
UPDATE projects SET lead_launches = lead_launches + 1 WHERE id = ? RETURNING lead_launches;

-- name: SetTaskGatedSHA :exec
UPDATE tasks SET gated_sha = ?, updated_at = ? WHERE id = ? AND state = 'done';

-- name: ClearTaskGatedSHA :exec
UPDATE tasks SET gated_sha = '', updated_at = ? WHERE id = ? AND state = 'done';

-- name: ClearGatedSHAMergeToDone :exec
UPDATE tasks SET gated_sha = '' WHERE id = ? AND state = 'done';

-- name: TaskGatedSHA :one
SELECT gated_sha FROM tasks WHERE id = ?;

-- name: ClearWorkspaceToken :exec
INSERT INTO notice_notifications(project_id, notified_at) VALUES (?, 0)
ON CONFLICT(project_id) DO UPDATE SET notified_at = 0;

-- name: UpdateTaskLaunch :exec
UPDATE tasks SET worktree_path = ?, herdr_workspace_id = ?, pane_id = ?, pane_label = ?,
    agent_name = ?, updated_at = ? WHERE id = ?;

-- name: UpdateTaskMerge :exec
UPDATE tasks SET pr_url = ?, landed_ref = ?, updated_at = ? WHERE id = ?;

-- name: SetTaskPRTitle :execresult
UPDATE tasks SET pr_title = ?, updated_at = ? WHERE id = ?;

-- name: InsertSignal :execresult
INSERT INTO signals(task_id, verb, note, data_json, at) VALUES (?, ?, ?, ?, ?);

-- name: TaskSignals :many
SELECT id, task_id, verb, note, data_json, at FROM signals
WHERE task_id = ? ORDER BY id DESC LIMIT ?;

-- name: TaskTransitions :many
SELECT id, task_id, from_state, to_state, source, note, at FROM transitions
WHERE task_id = ? ORDER BY id DESC LIMIT ?;

-- name: QueueMessage :execresult
INSERT INTO messages(task_id, body, created_at, status) VALUES (?, ?, ?, 'queued');

-- name: OldestQueuedMessage :one
SELECT id, task_id, body, created_at, COALESCE(delivered_at, 0) AS delivered_at, status
FROM messages WHERE task_id = ? AND status = 'queued' ORDER BY created_at, id LIMIT 1;

-- name: MarkMessageDelivered :exec
UPDATE messages SET status = 'delivered', delivered_at = ? WHERE id = ? AND status = 'queued';

-- name: Notices :many
SELECT id, project_id, COALESCE(task_id, 0) AS task_id, kind, summary, data_json,
    created_at, COALESCE(delivered_at, 0) AS delivered_at, COALESCE(acked_at, 0) AS acked_at
FROM notices WHERE project_id = ? ORDER BY id;

-- name: OpenNotices :many
SELECT id, project_id, COALESCE(task_id, 0) AS task_id, kind, summary, data_json,
    created_at, COALESCE(delivered_at, 0) AS delivered_at, COALESCE(acked_at, 0) AS acked_at
FROM notices WHERE project_id = ? AND acked_at IS NULL ORDER BY id;

-- name: OpenNoticeCount :one
SELECT COUNT(*) FROM notices WHERE project_id = ? AND acked_at IS NULL;

-- name: UndeliveredNotices :many
SELECT id, project_id, COALESCE(task_id, 0) AS task_id, kind, summary, data_json,
    created_at, 0 AS delivered_at, 0 AS acked_at
FROM notices WHERE project_id = ? AND delivered_at IS NULL AND acked_at IS NULL AND claim_token = '' ORDER BY id;

-- name: MarkNoticeDelivered :exec
UPDATE notices SET delivered_at = ?
WHERE id = ? AND project_id = ? AND delivered_at IS NULL AND acked_at IS NULL;

-- name: LastNoticeDelivery :one
SELECT CAST(COALESCE(MAX(delivered_at), 0) AS INTEGER) FROM notices WHERE project_id = ?;

-- name: LastNoticeNotification :one
SELECT CAST(COALESCE((SELECT notified_at FROM notice_notifications WHERE project_id = ?), 0) AS INTEGER);

-- name: RecordNoticeNotification :exec
INSERT INTO notice_notifications(project_id, notified_at) VALUES (?, ?)
ON CONFLICT(project_id) DO UPDATE SET notified_at = excluded.notified_at;

-- name: AckAllNotices :execresult
UPDATE notices SET acked_at = ?,
    claim_token = CASE WHEN NOT EXISTS (SELECT 1 FROM notice_delivery_receipts r WHERE r.project_id = notices.project_id AND r.owner_token = notices.claim_token) THEN '' ELSE notices.claim_token END,
    claimed_at = CASE WHEN NOT EXISTS (SELECT 1 FROM notice_delivery_receipts r WHERE r.project_id = notices.project_id AND r.owner_token = notices.claim_token) THEN 0 ELSE notices.claimed_at END
WHERE notices.project_id = ? AND notices.acked_at IS NULL AND (
    notices.claim_token = '' OR notices.claim_token NOT LIKE 'uncertain:%' AND NOT EXISTS (
        SELECT 1 FROM notice_delivery_receipts r WHERE r.project_id = notices.project_id AND r.owner_token = notices.claim_token
    ) OR EXISTS (
        SELECT 1 FROM notice_delivery_receipts r, json_each(r.notice_ids_json) n
        WHERE r.project_id = notices.project_id AND r.owner_token = notices.claim_token
          AND r.state = 'printed' AND CAST(n.value AS INTEGER) = notices.id
    )
);

-- name: AckNotice :execresult
UPDATE notices SET acked_at = ?,
    claim_token = CASE WHEN NOT EXISTS (SELECT 1 FROM notice_delivery_receipts r WHERE r.project_id = notices.project_id AND r.owner_token = notices.claim_token) THEN '' ELSE notices.claim_token END,
    claimed_at = CASE WHEN NOT EXISTS (SELECT 1 FROM notice_delivery_receipts r WHERE r.project_id = notices.project_id AND r.owner_token = notices.claim_token) THEN 0 ELSE notices.claimed_at END
WHERE notices.id = ? AND notices.project_id = ? AND notices.acked_at IS NULL AND (
    notices.claim_token = '' OR notices.claim_token NOT LIKE 'uncertain:%' AND NOT EXISTS (
        SELECT 1 FROM notice_delivery_receipts r WHERE r.project_id = notices.project_id AND r.owner_token = notices.claim_token
    ) OR EXISTS (
        SELECT 1 FROM notice_delivery_receipts r, json_each(r.notice_ids_json) n
        WHERE r.project_id = notices.project_id AND r.owner_token = notices.claim_token
          AND r.state = 'printed' AND CAST(n.value AS INTEGER) = notices.id
    )
);

-- name: ProjectByRoot :one
SELECT * FROM projects WHERE root = ?;

-- name: ProjectByName :one
SELECT * FROM projects WHERE name = ?;

-- name: ProjectByID :one
SELECT * FROM projects WHERE id = ?;

-- name: ProjectByLeadPane :one
SELECT * FROM projects WHERE lead_pane_id = ?;

-- name: Projects :many
SELECT * FROM projects ORDER BY name;

-- name: Task :one
SELECT * FROM tasks
WHERE project_id = sqlc.arg(project_id) AND (
    CAST('t' || seq AS TEXT) = CAST(sqlc.arg(identifier) AS TEXT)
);

-- name: TaskByID :one
SELECT * FROM tasks
WHERE project_id = ? AND id = ?;

-- name: TaskByPane :one
SELECT * FROM tasks
WHERE pane_id = ? AND state != 'torn-down' ORDER BY id DESC LIMIT 1;

-- name: TaskByWorktree :one
SELECT * FROM tasks
WHERE worktree_path = ? AND state != 'torn-down' ORDER BY id DESC LIMIT 1;

-- name: Tasks :many
SELECT * FROM tasks INDEXED BY tasks_project_state_idx
WHERE project_id = ? AND state NOT IN ('merged', 'reported', 'torn-down') ORDER BY seq;

-- name: AllTasks :many
SELECT * FROM tasks WHERE project_id = ? ORDER BY seq;

-- name: TasksInState :many
SELECT * FROM tasks INDEXED BY tasks_project_state_idx WHERE project_id = ? AND state = ? ORDER BY seq;

-- name: TasksWithPaneLabels :many
SELECT id, project_id, seq, type, title, short_name, state, worktree_path, pane_id, pane_label, agent_session_kind
FROM tasks INDEXED BY tasks_project_pane_label_idx
WHERE project_id = ? AND pane_label IN (SELECT value FROM json_each(sqlc.arg(labels_json))) ORDER BY seq;

-- name: TaskStateBySeq :one
SELECT id, project_id, seq, state FROM tasks INDEXED BY tasks_project_seq_idx WHERE project_id=? AND seq=?;

-- name: TaskExistsBySeq :one
SELECT EXISTS(SELECT 1 FROM tasks INDEXED BY tasks_project_seq_idx WHERE project_id=? AND seq=?);

-- name: PendingGroupRecoveryTaskIDs :many
SELECT r.task_id FROM tasks t INDEXED BY tasks_project_state_idx
JOIN task_recovery r ON r.task_id=t.id
WHERE t.project_id=? AND t.state<>'failed' AND r.status IN ('pending','running') AND r.generation LIKE '%/group/%' AND r.next_attempt_at<=?
ORDER BY t.seq;

-- name: OpenTaskSummaries :many
SELECT id, project_id, seq, title, short_name, state
FROM tasks INDEXED BY tasks_project_state_idx WHERE project_id=? AND state NOT IN ('merged','reported','torn-down') ORDER BY seq;

-- name: SpawningLaunchTasks :many
SELECT id, project_id, seq, state, profile, dispatch_rule, pane_id, pane_label, plan_revision,
       EXISTS(SELECT 1 FROM task_plan_revisions WHERE task_id=tasks.id) AS has_admitted_plan
FROM tasks INDEXED BY tasks_project_state_idx WHERE project_id=? AND state='spawning' ORDER BY seq;

-- name: MergedTaskCandidates :many
SELECT id, project_id, seq, title, state, landing_mode, pr_url
FROM tasks INDEXED BY tasks_project_state_idx WHERE project_id=? AND state='merged' ORDER BY seq;

-- name: QueuedMessageTaskIDs :many
SELECT t.id FROM tasks t JOIN messages m ON m.task_id=t.id
WHERE t.project_id=? AND m.status='queued' AND t.state NOT IN ('failed','lost') AND (t.state<>'done' OR t.type='change')
GROUP BY t.id ORDER BY t.seq;

-- name: QueuedTaskIDs :many
SELECT id FROM tasks INDEXED BY tasks_project_state_idx WHERE project_id = ? AND state = 'queued' ORDER BY queue_priority, seq;

-- name: MoveQueuedTaskToFront :execrows
UPDATE tasks SET queue_priority=(SELECT COALESCE(MIN(queued.queue_priority), 0)-1 FROM tasks AS queued WHERE queued.project_id=? AND queued.state='queued')
WHERE tasks.project_id=? AND tasks.id=? AND tasks.state='queued';

-- name: LiveTasks :many
SELECT id, project_id, seq, type, reviews_task_id, title, state, profile, dispatch_rule, landing_mode, autonomy_review, autonomy_land, branch, base_ref, worktree_path, herdr_workspace_id, pane_id, pane_label, agent_name, agent_session, pr_url, landed_ref, last_output_hash, last_worktree_hash, last_progress_at, agent_absent_since, created_at, updated_at, mount_id, launches, gated_sha, agent_server_started_at, idle_since, short_name, agent_session_kind, target_branch, pr_title, '' AS plan_json, report_kind, report_digest, report_manifest_json, containment_mode, containment_path, containment_marker, pane_shell_identity, agent_status, agent_status_since, plan_revision,
       EXISTS(SELECT 1 FROM task_plan_revisions WHERE task_id=tasks.id) AS has_admitted_plan
FROM tasks INDEXED BY tasks_project_state_idx
WHERE project_id = ? AND state IN ('spawning', 'working', 'needs-decision', 'blocked', 'stalled', 'done', 'merging') ORDER BY seq;

-- name: StallTasks :many
SELECT id, project_id, seq, title, state, pane_id, pane_label, worktree_path, last_output_hash, last_worktree_hash, last_progress_at, agent_status, agent_status_since
FROM tasks INDEXED BY tasks_project_state_idx
WHERE project_id = ? AND state IN ('working', 'stalled') ORDER BY seq;

-- name: UpdateTaskObservation :exec
UPDATE tasks SET pane_id = ?, herdr_workspace_id = ?, agent_session = ?, agent_session_kind = ?, agent_absent_since = ?, agent_server_started_at = ?, idle_since = ?,
    agent_status = CASE WHEN EXISTS(SELECT 1 FROM events WHERE task_id=tasks.id) THEN tasks.agent_status ELSE ? END,
    agent_status_since = CASE WHEN EXISTS(SELECT 1 FROM events WHERE task_id=tasks.id) THEN tasks.agent_status_since ELSE ? END,
    updated_at = ? WHERE tasks.id = ? AND (
        tasks.pane_id IS NOT ? OR herdr_workspace_id IS NOT ? OR agent_session IS NOT ? OR agent_session_kind IS NOT ? OR
        agent_absent_since IS NOT ? OR agent_server_started_at IS NOT ? OR idle_since IS NOT ? OR
        agent_status IS NOT ? OR agent_status_since IS NOT ?
    );

-- name: UpdateProjectObservation :exec
UPDATE projects SET lead_pane_id = sqlc.arg(pane_id), herdr_workspace_id = sqlc.arg(workspace_id), lead_absent_since = sqlc.arg(lead_absent_since)
WHERE id = sqlc.arg(project_id)
    AND lead_pane_id IS sqlc.arg(expected_lead_pane_id)
    AND herdr_workspace_id IS sqlc.arg(expected_workspace_id)
    AND lead_label IS sqlc.arg(expected_lead_label)
    AND (
        lead_pane_id IS NOT sqlc.arg(pane_id) OR
        herdr_workspace_id IS NOT sqlc.arg(workspace_id) OR
        lead_absent_since IS NOT sqlc.arg(lead_absent_since)
    );

-- name: UpdateProgress :exec
UPDATE tasks SET last_output_hash = ?, last_worktree_hash = ?, last_progress_at = ?, updated_at = ?
WHERE id = ? AND state = 'working';

-- name: ResetProgress :exec
UPDATE tasks SET last_output_hash = '', last_worktree_hash = '', last_progress_at = 0, updated_at = ?
WHERE id = ? AND state = 'working';

-- name: ResetTaskProgress :exec
UPDATE tasks SET last_output_hash = '', last_worktree_hash = '', last_progress_at = 0, idle_since = 0, updated_at = ?
WHERE id = ? AND state = 'working';

-- name: InsertNotice :execresult
INSERT INTO notices(project_id, task_id, kind, summary, data_json, created_at, delivered_at, acked_at)
VALUES (?, ?, ?, ?, ?, ?, NULL, NULL);

-- name: InsertEvent :exec
INSERT INTO events(received_at, kind, pane_id, data_json) VALUES (?, ?, ?, ?);

-- name: PruneEvents :exec
DELETE FROM events WHERE received_at < ?;
