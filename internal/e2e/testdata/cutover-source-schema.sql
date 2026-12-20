-- Schema of a posse.db at goose version 20261219232812, the only version the
-- cutover reads. Dumped from sqlite_master; it holds no rows.
CREATE TABLE actions (
    id INTEGER PRIMARY KEY,
    project_id INTEGER NOT NULL REFERENCES projects(id),
    task_id INTEGER NOT NULL REFERENCES tasks(id),
    command TEXT NOT NULL,
    kind TEXT GENERATED ALWAYS AS (CASE
        WHEN command IN ('teardown', 'pr-release') THEN 'close'
        WHEN command = 'start' THEN 'launch'
        WHEN command LIKE 'merge%' OR command = 'workspace-merge' THEN 'merge'
        ELSE command END) VIRTUAL,
    state TEXT NOT NULL DEFAULT 'pending' CHECK(state IN ('pending','done','failed','partial')),
    step TEXT NOT NULL,
    owner_pid INTEGER NOT NULL DEFAULT 0,
    owner_boot_id TEXT NOT NULL DEFAULT '',
    owner_start_time TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL DEFAULT (CAST(unixepoch('subsec')*1000 AS INTEGER)),
    updated_at INTEGER NOT NULL,
    finished_at INTEGER NOT NULL DEFAULT 0,
    attempts INTEGER NOT NULL DEFAULT 0,
    payload_json TEXT NOT NULL DEFAULT '{}'
);
CREATE TABLE approvals (
    id INTEGER PRIMARY KEY,
    task_id INTEGER NOT NULL REFERENCES tasks(id),
    action TEXT NOT NULL,
    user_quote TEXT NOT NULL,
    at INTEGER NOT NULL
, branch_sha TEXT NOT NULL DEFAULT '', actor TEXT, grant_source TEXT, config_approval_id INTEGER REFERENCES config_approvals(id), observed_config TEXT);
CREATE TABLE branch_author_invalidated_verdicts (
    task_id INTEGER PRIMARY KEY REFERENCES tasks(id) ON DELETE CASCADE,
    change_task_id INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    invalidated_at INTEGER NOT NULL
);
CREATE TABLE branch_authorship (
    repository TEXT NOT NULL,
    branch TEXT NOT NULL,
    task_id INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    attempt INTEGER NOT NULL CHECK (attempt > 0),
    generation INTEGER NOT NULL CHECK (generation > 0),
    head_sha TEXT NOT NULL,
    updated_at INTEGER NOT NULL,
    PRIMARY KEY (repository, branch)
);
CREATE TABLE "config_approvals" (
    id INTEGER PRIMARY KEY,
    project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    key TEXT NOT NULL,
    action TEXT NOT NULL CHECK (action IN ('set', 'unset', 'move')),
    value TEXT,
    user_quote TEXT NOT NULL CHECK (length(trim(user_quote)) > 0),
    at INTEGER NOT NULL,
    CHECK ((action IN ('set', 'move') AND value IS NOT NULL) OR (action = 'unset' AND value IS NULL))
);
CREATE TABLE decision_evidence (
    decision_id INTEGER PRIMARY KEY REFERENCES decisions(id),
    evidence BLOB NOT NULL,
    digest TEXT NOT NULL
);
CREATE TABLE decision_notice_cursors (
    project_id INTEGER PRIMARY KEY REFERENCES projects(id),
    last_notice_id INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE decisions (
    id INTEGER PRIMARY KEY,
    project_id INTEGER NOT NULL REFERENCES projects(id),
    task_id INTEGER NOT NULL REFERENCES tasks(id),
    origin TEXT NOT NULL,
    question TEXT NOT NULL,
    options_json TEXT NOT NULL,
    answer TEXT NOT NULL DEFAULT '',
    user_quote TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    answered_at INTEGER NOT NULL DEFAULT 0, kind TEXT NOT NULL DEFAULT '', task_launches INTEGER NOT NULL DEFAULT 0, obsolete_at INTEGER NOT NULL DEFAULT 0, obsolete_reason TEXT NOT NULL DEFAULT '', answer_actor TEXT NOT NULL DEFAULT 'user', answer_reason TEXT NOT NULL DEFAULT '',
    UNIQUE(project_id, origin)
);
CREATE TABLE "events" (
    id INTEGER PRIMARY KEY,
    received_at INTEGER NOT NULL,
    kind TEXT NOT NULL,
    pane_id TEXT NOT NULL DEFAULT '',
    data_json TEXT NOT NULL DEFAULT '{}',
    source TEXT NOT NULL DEFAULT '',
    name TEXT NOT NULL DEFAULT '',
    project_id INTEGER REFERENCES projects(id),
    task_id INTEGER REFERENCES tasks(id)
, applied_at INTEGER NOT NULL DEFAULT 0, action_id INTEGER REFERENCES actions(id));
CREATE TABLE fix_round_provider_findings (
    fix_round_id INTEGER NOT NULL REFERENCES validation_fix_rounds(id),
    finding_id INTEGER NOT NULL REFERENCES provider_findings(id),
    pattern_seq INTEGER NOT NULL,
    PRIMARY KEY (fix_round_id, finding_id)
);
CREATE TABLE goose_db_version (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		version_id INTEGER NOT NULL,
		is_applied INTEGER NOT NULL,
		tstamp TIMESTAMP DEFAULT (datetime('now'))
	);
CREATE TABLE greenhouse_review_requests (
    id INTEGER PRIMARY KEY,
    project_id INTEGER NOT NULL REFERENCES projects(id),
    task_id INTEGER NOT NULL REFERENCES tasks(id),
    repo TEXT NOT NULL,
    requested_head TEXT NOT NULL CHECK (length(requested_head) IN (40, 64)),
    provider TEXT NOT NULL CHECK (provider = 'greenhouse'),
    requested_at INTEGER NOT NULL,
    settled_at INTEGER NOT NULL,
    outcome TEXT NOT NULL CHECK (outcome IN ('verdict', 'refused', 'failed', 'head_mismatch')),
    verdict_id INTEGER REFERENCES verdicts(id),
    grant_id TEXT, failure_count INTEGER NOT NULL DEFAULT 0 CHECK (failure_count >= 0),
    CHECK (outcome <> 'verdict' OR verdict_id IS NOT NULL)
);
CREATE TABLE greenhouse_task_watches (
    task_id INTEGER PRIMARY KEY REFERENCES tasks(id),
    run_id TEXT NOT NULL,
    status TEXT NOT NULL,
    stage TEXT NOT NULL,
    run_observed_at INTEGER NOT NULL,
    stage_observed_at INTEGER NOT NULL,
    run_started_at INTEGER NOT NULL DEFAULT 0,
    stage_started_at INTEGER NOT NULL DEFAULT 0,
    stage_finished_at INTEGER NOT NULL DEFAULT 0,
    updated_at INTEGER NOT NULL,
    pane_id TEXT NOT NULL DEFAULT ''
);
CREATE TABLE lead_start_claims (
    project_id INTEGER PRIMARY KEY REFERENCES projects(id),
    claimed_at INTEGER NOT NULL
, holder TEXT NOT NULL DEFAULT 'unknown', pid INTEGER NOT NULL DEFAULT 0);
CREATE TABLE member_watch_errors (
    project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    repo TEXT NOT NULL,
    phase TEXT NOT NULL,
    error TEXT NOT NULL,
    updated_at INTEGER NOT NULL,
    PRIMARY KEY(project_id, repo, phase)
);
CREATE TABLE messages (
    id INTEGER PRIMARY KEY,
    task_id INTEGER NOT NULL REFERENCES tasks(id),
    body TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    delivered_at INTEGER,
    status TEXT NOT NULL DEFAULT 'queued'
, claim_token TEXT NOT NULL DEFAULT '', claimed_at INTEGER NOT NULL DEFAULT 0, wait_for_idle INTEGER NOT NULL DEFAULT 1);
CREATE TABLE mounts (
    id INTEGER PRIMARY KEY,
    project_id INTEGER NOT NULL REFERENCES projects(id),
    n INTEGER NOT NULL,
    path TEXT NOT NULL UNIQUE,
    state TEXT NOT NULL,
    task_id INTEGER REFERENCES tasks(id),
    acquired_at INTEGER NOT NULL DEFAULT 0,
    released_at INTEGER NOT NULL DEFAULT 0,
    UNIQUE(project_id, n)
);
CREATE TABLE notices (
    id INTEGER PRIMARY KEY,
    project_id INTEGER NOT NULL REFERENCES projects(id),
    task_id INTEGER REFERENCES tasks(id),
    kind TEXT NOT NULL,
    summary TEXT NOT NULL,
    data_json TEXT NOT NULL DEFAULT '{}',
    created_at INTEGER NOT NULL,
    delivered_at INTEGER,
    acked_at INTEGER
, claim_token TEXT NOT NULL DEFAULT '', claimed_at INTEGER NOT NULL DEFAULT 0, command_notified_at INTEGER NOT NULL DEFAULT 0, claim_session TEXT NOT NULL DEFAULT '');
CREATE TABLE posse_migration_checksums (version INTEGER PRIMARY KEY, sha256 TEXT NOT NULL);
CREATE TABLE pr_observations (
    id INTEGER PRIMARY KEY,
    project_id INTEGER NOT NULL REFERENCES projects(id),
    task_id INTEGER NOT NULL REFERENCES tasks(id),
    pr_url TEXT NOT NULL,
    head_sha TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL DEFAULT '',
    checks TEXT NOT NULL DEFAULT '',
    review TEXT NOT NULL DEFAULT '',
    mergeable TEXT NOT NULL DEFAULT '',
    merge_commit TEXT NOT NULL DEFAULT '',
    observed_at INTEGER NOT NULL
, repo TEXT NOT NULL DEFAULT '', confirmed_at INTEGER NOT NULL DEFAULT 0);
CREATE TABLE project_lookout_pollers (
    project_id INTEGER PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
    pid INTEGER NOT NULL,
    token TEXT NOT NULL,
    started_at INTEGER NOT NULL,
    heartbeat_at INTEGER NOT NULL,
    executable_path TEXT NOT NULL,
    executable_device INTEGER NOT NULL,
    executable_inode INTEGER NOT NULL,
    failure_notice_raised INTEGER NOT NULL DEFAULT 0
, executable_size INTEGER NOT NULL DEFAULT 0, executable_modified_at INTEGER NOT NULL DEFAULT 0, executable_version TEXT NOT NULL DEFAULT '');
CREATE TABLE project_repos (
    id INTEGER PRIMARY KEY,
    project_id INTEGER NOT NULL REFERENCES projects(id),
    name TEXT NOT NULL,
    path TEXT NOT NULL,
    default_branch TEXT NOT NULL,
    status TEXT NOT NULL DEFAULT 'active',
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL, origin_host TEXT NOT NULL DEFAULT '',
    UNIQUE(project_id, name),
    UNIQUE(project_id, path)
);
CREATE TABLE project_runtime (
    project_id INTEGER PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
    server_started_at TEXT NOT NULL DEFAULT ''
, recovery_generation TEXT NOT NULL DEFAULT '', recovery_owner_pid INTEGER NOT NULL DEFAULT 0, recovery_claimed_at INTEGER NOT NULL DEFAULT 0, lookout_pane_id TEXT NOT NULL DEFAULT '', lookout_retry_at INTEGER NOT NULL DEFAULT 0, lookout_failed_starts INTEGER NOT NULL DEFAULT 0, lookout_notice_raised INTEGER NOT NULL DEFAULT 0, lead_agent_kind TEXT NOT NULL DEFAULT '', lead_agent_session TEXT NOT NULL DEFAULT '');
CREATE TABLE project_watch_state (
    project_id INTEGER PRIMARY KEY REFERENCES projects(id),
    pr_polled_at INTEGER NOT NULL DEFAULT 0,
    pr_consecutive_failures INTEGER NOT NULL DEFAULT 0,
    checkout_checked_at INTEGER NOT NULL DEFAULT 0,
    root_behind_head TEXT NOT NULL DEFAULT ''
, pr_poll_claim_until INTEGER NOT NULL DEFAULT 0, pr_poll_claim_token TEXT NOT NULL DEFAULT '', reconcile_blocked_since INTEGER NOT NULL DEFAULT 0, reconcile_block_cause TEXT NOT NULL DEFAULT '', reconcile_block_notice_raised INTEGER NOT NULL DEFAULT 0, pr_poll_last_error TEXT NOT NULL DEFAULT '');
CREATE TABLE projects (
    id INTEGER PRIMARY KEY,
    name TEXT NOT NULL UNIQUE,
    root TEXT NOT NULL UNIQUE,
    default_branch TEXT NOT NULL DEFAULT '',
    herdr_workspace_id TEXT NOT NULL DEFAULT '',
    lead_pane_id TEXT NOT NULL DEFAULT '',
    lead_label TEXT NOT NULL DEFAULT '',
    lead_absent_since INTEGER NOT NULL DEFAULT 0,
    status TEXT NOT NULL DEFAULT 'active',
    created_at INTEGER NOT NULL,
    last_activity_at INTEGER NOT NULL
, lead_launches INTEGER NOT NULL DEFAULT 0, kind TEXT NOT NULL DEFAULT 'repo', down_at INTEGER NOT NULL DEFAULT 0, project_uuid TEXT NOT NULL DEFAULT '');
CREATE TABLE provider_finding_events (
    id INTEGER PRIMARY KEY,
    finding_id INTEGER NOT NULL REFERENCES provider_findings(id),
    event TEXT NOT NULL,
    note TEXT NOT NULL DEFAULT '',
    at INTEGER NOT NULL
);
CREATE TABLE provider_finding_patterns (
    task_id INTEGER NOT NULL REFERENCES tasks(id),
    seq INTEGER NOT NULL CHECK (seq > 0),
    key TEXT NOT NULL,
    title TEXT NOT NULL,
    rule TEXT NOT NULL,
    fix_guidance TEXT NOT NULL,
    PRIMARY KEY (task_id, seq),
    UNIQUE (task_id, key)
);
CREATE TABLE provider_findings (
    id INTEGER PRIMARY KEY,
    verdict_id INTEGER NOT NULL REFERENCES verdicts(id),
    task_id INTEGER NOT NULL REFERENCES tasks(id),
    provider TEXT NOT NULL,
    repo TEXT NOT NULL,
    head_sha TEXT NOT NULL CHECK (length(head_sha) IN (40, 64)),
    finding_key TEXT NOT NULL,
    pattern_seq INTEGER NOT NULL,
    path TEXT NOT NULL,
    line INTEGER NOT NULL CHECK (line > 0),
    excerpt TEXT NOT NULL,
    severity TEXT NOT NULL,
    origin TEXT NOT NULL,
    state TEXT NOT NULL CHECK (state IN ('open','fix_claimed','disputed','fixed')),
    UNIQUE (verdict_id, finding_key),
    FOREIGN KEY (task_id, pattern_seq) REFERENCES provider_finding_patterns(task_id, seq)
);
CREATE TABLE queued_task_declines (
    task_id INTEGER PRIMARY KEY REFERENCES tasks(id) ON DELETE CASCADE,
    reason TEXT NOT NULL,
    checked_at INTEGER NOT NULL
);
CREATE TABLE quota_exhaustions (
    task_id INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    launch INTEGER NOT NULL,
    agent TEXT NOT NULL,
    profile TEXT NOT NULL,
    line TEXT NOT NULL,
    resets TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL,
    fallback TEXT NOT NULL DEFAULT '',
    detail TEXT NOT NULL DEFAULT '',
    owner_pid INTEGER NOT NULL DEFAULT 0,
    observed_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    PRIMARY KEY (task_id, launch)
);
CREATE TABLE reclaimer_applied_items (
    project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    task_id INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    item_key TEXT NOT NULL,
    applied_at INTEGER NOT NULL,
    PRIMARY KEY (project_id, task_id, item_key)
);
CREATE TABLE remote_branch_cleanups (
    task_id INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    repo TEXT NOT NULL DEFAULT '',
    project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    branch TEXT NOT NULL,
    head_sha TEXT NOT NULL,
    cause TEXT NOT NULL,
    attempts INTEGER NOT NULL DEFAULT 1,
    failed_at INTEGER NOT NULL,
    PRIMARY KEY (task_id, repo)
);
CREATE TABLE repo_fetch_failures (
    project_id INTEGER NOT NULL REFERENCES projects(id),
    repo TEXT NOT NULL DEFAULT '',
    consecutive_failures INTEGER NOT NULL DEFAULT 0,
    last_error TEXT NOT NULL DEFAULT '',
    updated_at INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY(project_id, repo)
);
CREATE TABLE repo_watch_state (
    project_id INTEGER NOT NULL REFERENCES projects(id),
    repo TEXT NOT NULL,
    root_behind_head TEXT NOT NULL DEFAULT '', checkout_checked_at INTEGER NOT NULL DEFAULT 0, checkout_status TEXT NOT NULL DEFAULT '', checkout_reason TEXT NOT NULL DEFAULT '',
    PRIMARY KEY(project_id, repo)
);
CREATE TABLE report_acceptances (
    report_task_id INTEGER PRIMARY KEY REFERENCES tasks(id),
    report_digest TEXT NOT NULL,
    accepted_by TEXT NOT NULL CHECK (accepted_by = 'user'),
    recorded_by TEXT NOT NULL CHECK (recorded_by IN ('user', 'lead')),
    provenance TEXT NOT NULL CHECK (provenance IN ('user-command', 'lead-quote')),
    user_quote TEXT NOT NULL DEFAULT '',
    accepted_at INTEGER NOT NULL,
    CHECK (
        (recorded_by = 'user' AND provenance = 'user-command') OR
        (recorded_by = 'lead' AND provenance = 'lead-quote' AND length(trim(user_quote)) > 0)
    )
);
CREATE TABLE report_reviews (
    id INTEGER PRIMARY KEY,
    report_task_id INTEGER NOT NULL REFERENCES tasks(id),
    review_task_id INTEGER NOT NULL REFERENCES tasks(id),
    report_digest TEXT NOT NULL,
    verdict TEXT NOT NULL CHECK (verdict IN ('pass', 'changes_requested', 'inconclusive')),
    reviewer_launch INTEGER NOT NULL CHECK (reviewer_launch > 0),
    recorded_at INTEGER NOT NULL,
    UNIQUE(report_task_id, review_task_id, report_digest, reviewer_launch)
);
CREATE TABLE research_attempts (
    id INTEGER PRIMARY KEY,
    project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    task_id INTEGER REFERENCES tasks(id) ON DELETE CASCADE,
    parent_role TEXT NOT NULL CHECK (parent_role IN ('lead', 'worker')),
    parent_session TEXT NOT NULL DEFAULT '',
    parent_pid INTEGER NOT NULL DEFAULT 0,
    parent_identity TEXT NOT NULL DEFAULT '',
    harness TEXT NOT NULL CHECK (harness IN ('claude', 'codex', 'pi')),
    harness_version TEXT NOT NULL DEFAULT '',
    idempotency_key TEXT NOT NULL DEFAULT '',
    previous_id INTEGER REFERENCES research_attempts(id) ON DELETE SET NULL,
    child_id TEXT NOT NULL DEFAULT '',
    agent_type TEXT NOT NULL DEFAULT '',
    model TEXT NOT NULL DEFAULT '',
    tools TEXT NOT NULL DEFAULT '[]',
    access TEXT NOT NULL DEFAULT 'read-only' CHECK (access = 'read-only'),
    scope TEXT NOT NULL,
    prompt_digest TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL CHECK (state IN ('registered', 'running', 'completed', 'interrupted', 'cancelled', 'failed', 'refused')),
    resumable INTEGER NOT NULL DEFAULT 0 CHECK (resumable IN (0, 1)),
    session_ref TEXT NOT NULL DEFAULT '',
    runner_pid INTEGER NOT NULL DEFAULT 0,
    runner_identity TEXT NOT NULL DEFAULT '',
    child_pid INTEGER NOT NULL DEFAULT 0,
    child_identity TEXT NOT NULL DEFAULT '',
    usage TEXT NOT NULL DEFAULT '{}',
    result_path TEXT NOT NULL DEFAULT '',
    result_bytes INTEGER NOT NULL DEFAULT 0,
    result_digest TEXT NOT NULL DEFAULT '',
    result_truncated INTEGER NOT NULL DEFAULT 0 CHECK (result_truncated IN (0, 1)),
    note TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    ended_at INTEGER,
    CHECK ((parent_role = 'worker') = (task_id IS NOT NULL))
);
CREATE TABLE resource_leases (
    id INTEGER PRIMARY KEY,
    resource_type TEXT NOT NULL CHECK(resource_type IN ('path', 'git_ref')),
    scope_root TEXT NOT NULL DEFAULT '',
    scope_path TEXT NOT NULL,
    owner_project_id INTEGER NOT NULL REFERENCES projects(id),
    owner_task_id INTEGER REFERENCES tasks(id),
    owner TEXT NOT NULL,
    source_key TEXT NOT NULL UNIQUE,
    custody_token TEXT NOT NULL,
    intent_id INTEGER NOT NULL DEFAULT 0,
    mount_id INTEGER REFERENCES mounts(id) ON DELETE CASCADE,
    owner_pid INTEGER NOT NULL DEFAULT 0,
    owner_boot_id TEXT NOT NULL DEFAULT '',
    owner_start_time TEXT NOT NULL DEFAULT '',
    custody TEXT NOT NULL DEFAULT 'held' CHECK(custody IN ('held', 'recovery')),
    acquired_at INTEGER NOT NULL,
    CHECK((resource_type = 'path' AND scope_root = '') OR (resource_type = 'git_ref' AND scope_root <> ''))
);
CREATE TABLE review_cap_grants (
    task_id INTEGER PRIMARY KEY REFERENCES tasks(id),
    decision_id INTEGER NOT NULL REFERENCES decisions(id),
    round INTEGER NOT NULL CHECK(round > 0),
    result_json TEXT NOT NULL,
    created_at INTEGER NOT NULL
);
CREATE TABLE review_carries (
    ship_task_id INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    repository TEXT NOT NULL,
    from_head TEXT NOT NULL CHECK (length(from_head) IN (40, 64)),
    to_head TEXT NOT NULL CHECK (length(to_head) IN (40, 64)),
    target_commit_sha TEXT NOT NULL CHECK (length(target_commit_sha) IN (40, 64)),
    tree TEXT NOT NULL CHECK (length(tree) IN (40, 64)),
    created_at INTEGER NOT NULL,
    PRIMARY KEY (ship_task_id, repository, from_head, to_head)
);
CREATE TABLE review_dispositions (
    id INTEGER PRIMARY KEY,
    ship_task_id INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    head_sha TEXT NOT NULL CHECK (length(head_sha) IN (40, 64)),
    decision_id INTEGER REFERENCES decisions(id),
    user_quote TEXT NOT NULL DEFAULT '',
    at INTEGER NOT NULL
, actor TEXT NOT NULL DEFAULT 'user', reason TEXT NOT NULL DEFAULT '');
CREATE TABLE review_finding_events (
    id INTEGER PRIMARY KEY,
    finding_id INTEGER NOT NULL REFERENCES review_findings(id) ON DELETE CASCADE,
    round INTEGER NOT NULL CHECK (round >= 0),
    event TEXT NOT NULL,
    actor TEXT NOT NULL,
    note TEXT NOT NULL DEFAULT '',
    user_quote TEXT NOT NULL DEFAULT '',
    at INTEGER NOT NULL
);
CREATE TABLE review_findings (
    id INTEGER PRIMARY KEY,
    ship_task_id INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    seq INTEGER NOT NULL CHECK (seq > 0),
    pattern_id INTEGER NOT NULL REFERENCES review_patterns(id),
    fingerprint TEXT NOT NULL CHECK (length(fingerprint) = 64),
    round INTEGER NOT NULL CHECK (round > 0),
    repository TEXT NOT NULL,
    path TEXT NOT NULL,
    symbol TEXT NOT NULL,
    excerpt TEXT NOT NULL,
    line_at_report INTEGER NOT NULL CHECK (line_at_report > 0),
    head_sha TEXT NOT NULL CHECK (length(head_sha) IN (40, 64)),
    severity TEXT NOT NULL CHECK (severity IN ('P0', 'P1', 'P2', 'P3', 'unclassified')),
    origin TEXT NOT NULL CHECK (origin IN ('introduced', 'pre_existing')),
    in_scope INTEGER NOT NULL CHECK (in_scope IN (0, 1)),
    state TEXT NOT NULL CHECK (state IN ('open', 'fix_claimed', 'unverified', 'fixed', 'disputed', 'regressed', 'accepted', 'deferred', 'withdrawn')),
    follow_up_url TEXT NOT NULL DEFAULT '',
    inherited_from INTEGER REFERENCES review_findings(id),
    UNIQUE (ship_task_id, seq),
    UNIQUE (ship_task_id, fingerprint)
);
CREATE TABLE review_patterns (
    id INTEGER PRIMARY KEY,
    ship_task_id INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    seq INTEGER NOT NULL CHECK (seq > 0),
    key TEXT NOT NULL,
    title TEXT NOT NULL,
    rule TEXT NOT NULL,
    root_cause TEXT NOT NULL,
    fix_guidance TEXT NOT NULL,
    merged_into INTEGER REFERENCES review_patterns(id),
    created_round INTEGER NOT NULL CHECK (created_round > 0),
    UNIQUE (ship_task_id, seq),
    UNIQUE (ship_task_id, key),
    CHECK (merged_into IS NULL OR merged_into <> id)
);
CREATE TABLE review_receipts (
    task_id INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    repository TEXT NOT NULL,
    run_id TEXT NOT NULL,
    head_sha TEXT NOT NULL CHECK (length(head_sha) = 40 OR length(head_sha) = 64),
    review_status TEXT NOT NULL,
    reviewer_profile TEXT NOT NULL,
    reviewer_model TEXT NOT NULL,
    report_sha256 TEXT NOT NULL CHECK (length(report_sha256) = 64),
    receipt_sha256 TEXT NOT NULL CHECK (length(receipt_sha256) = 64),
    observed_at INTEGER NOT NULL,
    PRIMARY KEY(task_id, receipt_sha256)
);
CREATE TABLE review_rounds (
    ship_task_id INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    round INTEGER NOT NULL CHECK (round > 0),
    review_task_id INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    repository TEXT NOT NULL,
    scope_kind TEXT NOT NULL CHECK (scope_kind IN ('full', 'delta', 'full_fallback')),
    scope_base_sha TEXT NOT NULL CHECK (length(scope_base_sha) IN (40, 64)),
    head_sha TEXT NOT NULL CHECK (length(head_sha) IN (40, 64)),
    target_commit_sha TEXT NOT NULL CHECK (length(target_commit_sha) IN (40, 64)),
    baseline_tree TEXT NOT NULL CHECK (length(baseline_tree) IN (40, 64)),
    delta_sha256 TEXT NOT NULL CHECK (length(delta_sha256) = 64),
    conflicted_paths_json TEXT NOT NULL DEFAULT '[]',
    status TEXT NOT NULL CHECK (status IN ('admitted', 'verdict', 'void')),
    verdict TEXT CHECK (verdict IN ('pass', 'changes_requested', 'inconclusive')),
    created_at INTEGER NOT NULL,
    PRIMARY KEY (ship_task_id, review_task_id, repository),
    CHECK ((status = 'verdict' AND verdict IS NOT NULL) OR (status IN ('admitted', 'void') AND verdict IS NULL))
);
CREATE TABLE review_targets (
    task_id INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    repository TEXT NOT NULL,
    commit_sha TEXT NOT NULL CHECK (length(commit_sha) = 40 OR length(commit_sha) = 64),
    PRIMARY KEY(task_id, repository)
);
CREATE TABLE review_verdicts (
    task_id INTEGER PRIMARY KEY REFERENCES tasks(id) ON DELETE CASCADE,
    signal_id INTEGER NOT NULL,
    verdict TEXT NOT NULL CHECK (verdict IN ('pass', 'changes_requested', 'inconclusive')),
    report_sha256 TEXT NOT NULL CHECK (length(report_sha256) = 64),
    targets_json TEXT NOT NULL,
    launch_number INTEGER NOT NULL CHECK (launch_number > 0),
    profile_name TEXT NOT NULL,
    configured_model TEXT NOT NULL,
    model_known INTEGER NOT NULL,
    created_at INTEGER NOT NULL
);
CREATE TABLE signals (
    id INTEGER PRIMARY KEY,
    task_id INTEGER NOT NULL REFERENCES tasks(id),
    verb TEXT NOT NULL,
    note TEXT NOT NULL DEFAULT '',
    data_json TEXT NOT NULL DEFAULT '{}',
    at INTEGER NOT NULL
);
CREATE TABLE task_branch_removal_authorizations (
    project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    task_id INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    intent_id INTEGER NOT NULL,
    ref TEXT NOT NULL,
    tip TEXT NOT NULL,
    authorized_at INTEGER NOT NULL,
    PRIMARY KEY (project_id, task_id, ref)
);
CREATE TABLE task_launch_identities (
    task_id INTEGER NOT NULL REFERENCES tasks(id),
    launch_number INTEGER NOT NULL CHECK (launch_number > 0),
    profile_name TEXT NOT NULL DEFAULT '',
    configured_model TEXT NOT NULL DEFAULT '',
    model_known INTEGER NOT NULL DEFAULT 0 CHECK (model_known IN (0, 1)), plan_revision INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (task_id, launch_number)
);
CREATE TABLE task_launch_usage (
    task_id INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    launch INTEGER NOT NULL CHECK (launch > 0),
    session_id TEXT NOT NULL,
    session_kind TEXT NOT NULL,
    input_tokens INTEGER NOT NULL DEFAULT 0 CHECK (input_tokens >= 0),
    output_tokens INTEGER NOT NULL DEFAULT 0 CHECK (output_tokens >= 0),
    cache_read_tokens INTEGER NOT NULL DEFAULT 0 CHECK (cache_read_tokens >= 0),
    cache_write_tokens INTEGER NOT NULL DEFAULT 0 CHECK (cache_write_tokens >= 0),
    cost_usd REAL,
    profile TEXT NOT NULL DEFAULT '',
    updated_at INTEGER NOT NULL,
    PRIMARY KEY(task_id, launch, session_id)
);
CREATE TABLE task_repos (
    id INTEGER PRIMARY KEY,
    task_id INTEGER NOT NULL REFERENCES tasks(id),
    repo TEXT NOT NULL,
    worktree_path TEXT NOT NULL,
    base_ref TEXT NOT NULL,
    landing_mode TEXT NOT NULL,
    state TEXT NOT NULL DEFAULT 'open',
    gated_sha TEXT NOT NULL DEFAULT '',
    pr_url TEXT NOT NULL DEFAULT '',
    landed_ref TEXT NOT NULL DEFAULT '',
    updated_at INTEGER NOT NULL, target_branch TEXT NOT NULL DEFAULT '',
    UNIQUE(task_id, repo)
);
CREATE TABLE task_review_usage (
    request_id INTEGER PRIMARY KEY REFERENCES greenhouse_review_requests(id) ON DELETE CASCADE,
    task_id INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    input_tokens INTEGER NOT NULL DEFAULT 0 CHECK (input_tokens >= 0),
    output_tokens INTEGER NOT NULL DEFAULT 0 CHECK (output_tokens >= 0),
    cache_read_tokens INTEGER NOT NULL DEFAULT 0 CHECK (cache_read_tokens >= 0),
    cache_write_tokens INTEGER NOT NULL DEFAULT 0 CHECK (cache_write_tokens >= 0),
    cost_usd REAL,
    usage_json TEXT NOT NULL
);
CREATE TABLE task_skill_uses (
    task_id INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    skill TEXT NOT NULL,
    uses INTEGER NOT NULL DEFAULT 1,
    first_at INTEGER NOT NULL,
    last_at INTEGER NOT NULL,
    PRIMARY KEY (task_id, skill)
);
CREATE TABLE task_spec_checks (
    task_id INTEGER PRIMARY KEY REFERENCES tasks(id) ON DELETE CASCADE,
    checked_at INTEGER NOT NULL
);
CREATE TABLE tasks (
    id INTEGER PRIMARY KEY,
    project_id INTEGER NOT NULL REFERENCES projects(id),
    seq INTEGER NOT NULL,
    type TEXT NOT NULL,
    reviews_task_id INTEGER REFERENCES tasks(id),
    title TEXT NOT NULL,
    state TEXT NOT NULL,
    profile TEXT NOT NULL DEFAULT '',
    dispatch_rule TEXT NOT NULL DEFAULT '',
    landing_mode TEXT NOT NULL,
    autonomy_review TEXT NOT NULL DEFAULT 'ask',
    autonomy_land TEXT NOT NULL DEFAULT 'ask',
    branch TEXT NOT NULL DEFAULT '',
    base_ref TEXT NOT NULL DEFAULT '',
    worktree_path TEXT NOT NULL DEFAULT '',
    herdr_workspace_id TEXT NOT NULL DEFAULT '',
    pane_id TEXT NOT NULL DEFAULT '',
    pane_label TEXT NOT NULL DEFAULT '',
    agent_name TEXT NOT NULL DEFAULT '',
    agent_session TEXT NOT NULL DEFAULT '',
    pr_url TEXT NOT NULL DEFAULT '',
    landed_ref TEXT NOT NULL DEFAULT '',
    last_output_hash TEXT NOT NULL DEFAULT '',
    last_worktree_hash TEXT NOT NULL DEFAULT '',
    last_progress_at INTEGER NOT NULL DEFAULT 0,
    agent_absent_since INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL, mount_id INTEGER REFERENCES mounts(id), launches INTEGER NOT NULL DEFAULT 0, gated_sha TEXT NOT NULL DEFAULT '', agent_server_started_at TEXT NOT NULL DEFAULT '', idle_since INTEGER NOT NULL DEFAULT 0, short_name TEXT NOT NULL DEFAULT '', agent_session_kind TEXT NOT NULL DEFAULT '', target_branch TEXT NOT NULL DEFAULT '', pr_title TEXT NOT NULL DEFAULT '', plan_json TEXT NOT NULL DEFAULT '', report_kind TEXT NOT NULL DEFAULT '', report_digest TEXT NOT NULL DEFAULT '', report_manifest_json TEXT NOT NULL DEFAULT '', containment_mode TEXT NOT NULL DEFAULT '', containment_path TEXT NOT NULL DEFAULT '', containment_marker TEXT NOT NULL DEFAULT '', pane_shell_identity TEXT NOT NULL DEFAULT '', agent_status TEXT NOT NULL DEFAULT '', agent_status_since INTEGER NOT NULL DEFAULT 0, workflow_run_id TEXT NOT NULL DEFAULT '', plan_revision INTEGER NOT NULL DEFAULT 0, queue_priority INTEGER NOT NULL DEFAULT 0, close_reason TEXT NOT NULL DEFAULT '', members_json TEXT GENERATED ALWAYS AS (CASE WHEN json_valid(plan_json) THEN json_extract(plan_json,'$.execution.members') END) VIRTUAL, after_json TEXT GENERATED ALWAYS AS (CASE WHEN json_valid(plan_json) THEN json_extract(plan_json,'$.dependencies') END) VIRTUAL, harness TEXT NOT NULL DEFAULT '', model TEXT NOT NULL DEFAULT '', skills_json TEXT NOT NULL DEFAULT '[]',
    UNIQUE(project_id, seq)
);
CREATE TABLE validation_candidates (
    id INTEGER PRIMARY KEY,
    task_id INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    repo TEXT NOT NULL DEFAULT '',
    generation INTEGER NOT NULL CHECK (generation > 0),
    submitted_sha TEXT NOT NULL CHECK (length(submitted_sha) IN (40, 64)),
    candidate_sha TEXT NOT NULL CHECK (length(candidate_sha) IN (40, 64)),
    target_sha TEXT NOT NULL CHECK (length(target_sha) IN (40, 64)),
    expected_remote_sha TEXT NOT NULL DEFAULT '' CHECK (expected_remote_sha = '' OR length(expected_remote_sha) IN (40, 64)),
    observed_author_sha TEXT NOT NULL DEFAULT '',
    ref_name TEXT NOT NULL,
    worktree_path TEXT NOT NULL,
    state TEXT NOT NULL CHECK (state IN ('preparing', 'active', 'stale', 'promoting', 'promoted', 'superseded', 'discarded')),
    promoted_sha TEXT NOT NULL DEFAULT '',
    summary TEXT NOT NULL,
    verification TEXT NOT NULL DEFAULT '',
    proof TEXT NOT NULL DEFAULT '',
    risk TEXT NOT NULL DEFAULT '',
    refresh INTEGER NOT NULL DEFAULT 0 CHECK (refresh IN (0, 1)),
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    UNIQUE (task_id, repo, generation),
    CHECK (state <> 'promoted' OR promoted_sha = candidate_sha)
);
CREATE TABLE "validation_fix_rounds" (
    id INTEGER PRIMARY KEY,
    ship_task_id INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    kind TEXT NOT NULL CHECK (kind IN ('gate', 'ci', 'review', 'freshness')),
    seq INTEGER NOT NULL CHECK (seq > 0),
    expected_base_head TEXT NOT NULL CHECK (length(expected_base_head) IN (40, 64)),
    dedupe_key TEXT NOT NULL,
    message_id INTEGER NOT NULL,
    created_at INTEGER NOT NULL, member_heads_json TEXT NOT NULL DEFAULT '[]',
    UNIQUE (ship_task_id, kind, seq),
    UNIQUE (ship_task_id, kind, dedupe_key)
);
CREATE TABLE validation_stage_results (
    id INTEGER PRIMARY KEY,
    task_id INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    candidate_id INTEGER NOT NULL REFERENCES validation_candidates(id) ON DELETE CASCADE,
    repo TEXT NOT NULL DEFAULT '',
    stage TEXT NOT NULL CHECK (stage IN ('test', 'docs', 'lint')),
    candidate_sha TEXT NOT NULL CHECK (length(candidate_sha) IN (40, 64)),
    target_sha TEXT NOT NULL CHECK (length(target_sha) IN (40, 64)),
    config_sha256 TEXT NOT NULL CHECK (length(config_sha256) = 64),
    status TEXT NOT NULL CHECK (status IN ('passed', 'failed', 'invalidated')),
    summary TEXT NOT NULL,
    evidence TEXT NOT NULL,
    coverage TEXT NOT NULL DEFAULT '',
    invalidated_by_sha TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL, invalidated_from_status TEXT NOT NULL DEFAULT ''
    CHECK (invalidated_from_status IN ('', 'passed', 'failed')),
    UNIQUE (candidate_id, stage, candidate_sha),
    CHECK (invalidated_by_sha = '' OR length(invalidated_by_sha) IN (40, 64))
);
CREATE TABLE verdicts (
    id INTEGER PRIMARY KEY,
    task_id INTEGER NOT NULL REFERENCES tasks(id),
    repo TEXT NOT NULL,
    provider TEXT NOT NULL CHECK (provider IN ('builtin', 'greenhouse')),
    protocol TEXT NOT NULL DEFAULT '',
    grant_id TEXT UNIQUE,
    head_sha TEXT NOT NULL CHECK (length(head_sha) IN (40, 64)),
    target_sha TEXT NOT NULL CHECK (length(target_sha) IN (40, 64)),
    review_base_sha TEXT NOT NULL CHECK (length(review_base_sha) IN (40, 64)),
    verdict TEXT NOT NULL CHECK (verdict IN ('clean', 'findings', 'inconclusive')),
    blocking INTEGER NOT NULL CHECK (blocking >= 0),
    rules_digest TEXT NOT NULL DEFAULT '',
    config_digest TEXT NOT NULL DEFAULT '',
    input_digest TEXT NOT NULL DEFAULT '',
    backend TEXT NOT NULL DEFAULT '',
    model TEXT NOT NULL DEFAULT '',
    findings_digest TEXT NOT NULL DEFAULT '',
    findings_path TEXT NOT NULL DEFAULT '',
    mode TEXT NOT NULL CHECK (mode IN ('parallel', 'gate')),
    recorded_at INTEGER NOT NULL, scope_revision INTEGER NOT NULL DEFAULT 0,
    CHECK (verdict = 'findings' OR blocking = 0)
);
CREATE TABLE verified_pr_heads (
    task_id INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    pr_url TEXT NOT NULL,
    head_sha TEXT NOT NULL,
    PRIMARY KEY (task_id, pr_url, head_sha)
);
CREATE INDEX actions_pending ON actions(project_id,state,id);
CREATE INDEX actions_task ON actions(task_id,state,id);
CREATE INDEX branch_author_invalidated_verdicts_change_idx ON branch_author_invalidated_verdicts(change_task_id);
CREATE INDEX branch_authorship_task_idx ON branch_authorship(task_id);
CREATE UNIQUE INDEX decisions_one_pending_recovery_idx ON decisions(task_id)
    WHERE kind='recovery' AND answered_at=0 AND obsolete_at=0;
CREATE INDEX decisions_project_pending_idx ON decisions(project_id, answered_at, id);
CREATE INDEX events_task_kind ON events(task_id, kind, id);
CREATE UNIQUE INDEX greenhouse_review_requests_grant_idx ON greenhouse_review_requests(task_id, repo, grant_id) WHERE grant_id IS NOT NULL;
CREATE INDEX greenhouse_review_requests_project_idx ON greenhouse_review_requests(project_id, requested_at);
CREATE INDEX messages_claim_idx ON messages(task_id, status, claimed_at);
CREATE INDEX messages_queue_idx ON messages(task_id, status, created_at);
CREATE INDEX mounts_project_state_idx ON mounts(project_id, state, n);
CREATE INDEX notices_claim_idx ON notices(project_id, claim_token, delivered_at, acked_at);
CREATE UNIQUE INDEX notices_message_delivery_uncertain_idx
ON notices(project_id, task_id, json_extract(data_json, '$.message_id'))
WHERE kind='message_delivery_uncertain';
CREATE INDEX notices_open_idx ON notices(project_id, acked_at, delivered_at);
CREATE INDEX notices_project_id_idx ON notices(project_id, id);
CREATE INDEX notices_sandbox_episode_idx ON notices(task_id, id) WHERE kind IN ('sandbox_missing','sandbox_recovered');
CREATE INDEX notices_task_kind_idx ON notices(task_id, kind);
CREATE UNIQUE INDEX notices_worker_exited_once ON notices(task_id) WHERE kind = 'worker_exited';
CREATE UNIQUE INDEX pr_observations_delivery ON pr_observations(task_id, repo);
CREATE UNIQUE INDEX projects_project_uuid_idx ON projects(project_uuid);
CREATE INDEX provider_findings_head_idx ON provider_findings(task_id, repo, head_sha);
CREATE INDEX provider_findings_task_idx ON provider_findings(task_id, state, severity);
CREATE INDEX report_reviews_target_idx ON report_reviews(report_task_id, report_digest, verdict, recorded_at);
CREATE INDEX research_attempts_child_idx ON research_attempts(harness, child_id) WHERE child_id <> '';
CREATE UNIQUE INDEX research_attempts_key_idx ON research_attempts(project_id, harness, idempotency_key) WHERE idempotency_key <> '';
CREATE INDEX research_attempts_parent_idx ON research_attempts(project_id, task_id, state);
CREATE INDEX resource_leases_intent_idx ON resource_leases(intent_id) WHERE intent_id != 0;
CREATE INDEX resource_leases_owner_idx ON resource_leases(owner_project_id, owner_task_id, custody);
CREATE INDEX resource_leases_scope_idx ON resource_leases(resource_type, scope_root);
CREATE UNIQUE INDEX review_cap_final_review_once ON notices(task_id) WHERE kind='review_cap_final_review';
CREATE INDEX review_dispositions_ship_idx ON review_dispositions(ship_task_id, at, id);
CREATE INDEX review_finding_events_finding_idx ON review_finding_events(finding_id, id);
CREATE INDEX review_findings_pattern_idx ON review_findings(pattern_id, seq);
CREATE INDEX review_findings_ship_idx ON review_findings(ship_task_id, state, severity);
CREATE INDEX review_patterns_ship_idx ON review_patterns(ship_task_id, seq);
CREATE INDEX review_rounds_ship_idx ON review_rounds(ship_task_id, round, repository);
CREATE INDEX signals_task_verb ON signals(task_id, verb, id);
CREATE INDEX task_launch_usage_task_idx ON task_launch_usage(task_id, launch);
CREATE INDEX task_review_usage_task_idx ON task_review_usage(task_id);
CREATE INDEX tasks_pane_idx ON tasks(pane_id);
CREATE INDEX tasks_project_pane_label_idx ON tasks(project_id, pane_label, seq);
CREATE INDEX tasks_project_seq_idx ON tasks(project_id, seq);
CREATE INDEX tasks_project_state_idx ON tasks(project_id, state);
CREATE INDEX tasks_project_workflow_idx ON tasks(project_id, workflow_run_id, seq);
CREATE UNIQUE INDEX validation_candidates_one_live_idx ON validation_candidates(task_id, repo)
    WHERE state IN ('preparing', 'active', 'stale', 'promoting');
CREATE INDEX validation_candidates_task_idx ON validation_candidates(task_id, repo, generation);
CREATE INDEX validation_fix_rounds_ship_idx ON validation_fix_rounds(ship_task_id, kind, seq);
CREATE INDEX validation_stage_results_candidate_idx ON validation_stage_results(candidate_id, stage, created_at);
CREATE INDEX verdicts_task_idx ON verdicts(task_id, recorded_at DESC);
CREATE VIEW current_verdicts AS
SELECT v.* FROM verdicts v JOIN tasks t ON t.id = v.task_id
WHERE v.provider <> 'greenhouse'
   OR v.scope_revision = COALESCE(json_extract(NULLIF(t.plan_json, ''), '$.scope_amendments[#-1].revision'), 0);
CREATE TRIGGER fix_round_provider_findings_immutable BEFORE UPDATE ON fix_round_provider_findings
BEGIN SELECT RAISE(ABORT, 'provider finding fix-round binding is immutable'); END;
CREATE TRIGGER greenhouse_review_requests_immutable BEFORE UPDATE ON greenhouse_review_requests
WHEN NOT (
    OLD.outcome IN ('failed', 'refused') AND OLD.grant_id IS NOT NULL AND
    NEW.id = OLD.id AND NEW.project_id = OLD.project_id AND NEW.task_id = OLD.task_id AND
    NEW.repo = OLD.repo AND NEW.requested_head = OLD.requested_head AND NEW.provider = OLD.provider AND
    NEW.requested_at = OLD.requested_at AND NEW.grant_id = OLD.grant_id AND
    NEW.failure_count = OLD.failure_count + CASE WHEN NEW.outcome = 'failed' THEN 1 ELSE 0 END AND
    NEW.settled_at >= OLD.settled_at AND NEW.outcome IN ('failed', 'verdict', 'refused', 'head_mismatch')
)
BEGIN SELECT RAISE(ABORT, 'Greenhouse review request is immutable'); END;
CREATE TRIGGER greenhouse_review_requests_no_delete BEFORE DELETE ON greenhouse_review_requests
BEGIN SELECT RAISE(ABORT, 'Greenhouse review request is insert-only'); END;
CREATE TRIGGER provider_finding_events_immutable BEFORE UPDATE ON provider_finding_events
BEGIN SELECT RAISE(ABORT, 'provider finding event is immutable'); END;
CREATE TRIGGER provider_finding_patterns_immutable BEFORE UPDATE ON provider_finding_patterns
BEGIN SELECT RAISE(ABORT, 'provider finding pattern is immutable'); END;
CREATE TRIGGER provider_findings_evidence_immutable
BEFORE UPDATE OF verdict_id, task_id, provider, repo, head_sha, finding_key, pattern_seq, path, line, excerpt, severity, origin ON provider_findings
BEGIN SELECT RAISE(ABORT, 'provider finding evidence is immutable'); END;
CREATE TRIGGER research_attempts_identity_immutable
BEFORE UPDATE OF project_id, task_id, parent_role, harness, idempotency_key, previous_id, scope, access, prompt_digest, created_at ON research_attempts
BEGIN SELECT RAISE(ABORT, 'research attempt identity is immutable'); END;
CREATE TRIGGER review_cap_grants_immutable BEFORE UPDATE ON review_cap_grants
BEGIN SELECT RAISE(ABORT, 'Review cap grant is immutable'); END;
CREATE TRIGGER review_carries_immutable BEFORE UPDATE ON review_carries
BEGIN SELECT RAISE(ABORT, 'review carry is immutable'); END;
CREATE TRIGGER review_dispositions_immutable BEFORE UPDATE ON review_dispositions
BEGIN SELECT RAISE(ABORT, 'review disposition is immutable'); END;
CREATE TRIGGER review_finding_events_immutable BEFORE UPDATE ON review_finding_events
BEGIN SELECT RAISE(ABORT, 'review finding event is immutable'); END;
CREATE TRIGGER review_findings_evidence_immutable
BEFORE UPDATE OF ship_task_id, seq, pattern_id, fingerprint, round, repository,
    path, symbol, excerpt, line_at_report, head_sha, inherited_from ON review_findings
BEGIN SELECT RAISE(ABORT, 'review finding evidence is immutable'); END;
CREATE TRIGGER review_patterns_definition_immutable
BEFORE UPDATE OF ship_task_id, seq, key, title, rule, root_cause, fix_guidance, created_round ON review_patterns
BEGIN SELECT RAISE(ABORT, 'review pattern definition is immutable'); END;
CREATE TRIGGER review_receipts_immutable BEFORE UPDATE ON review_receipts
BEGIN SELECT RAISE(ABORT, 'review receipt is immutable'); END;
CREATE TRIGGER review_rounds_binding_immutable
BEFORE UPDATE OF ship_task_id, round, review_task_id, repository, scope_kind,
    scope_base_sha, head_sha, target_commit_sha, baseline_tree, delta_sha256,
    conflicted_paths_json, created_at ON review_rounds
BEGIN SELECT RAISE(ABORT, 'review round binding is immutable'); END;
CREATE TRIGGER review_rounds_terminal_status_immutable
BEFORE UPDATE OF status, verdict ON review_rounds
WHEN OLD.status = 'void'
    OR (OLD.status = 'verdict' AND NOT (NEW.status = 'void' AND NEW.verdict IS NULL))
    OR NEW.status NOT IN ('verdict', 'void')
    OR (NEW.status = 'verdict' AND NEW.verdict IS NULL)
    OR (NEW.status = 'void' AND NEW.verdict IS NOT NULL)
BEGIN SELECT RAISE(ABORT, 'review round status is terminal'); END;
CREATE TRIGGER review_targets_immutable BEFORE UPDATE ON review_targets
BEGIN SELECT RAISE(ABORT, 'review target is immutable'); END;
CREATE TRIGGER review_verdicts_immutable BEFORE UPDATE ON review_verdicts
BEGIN SELECT RAISE(ABORT, 'review verdict is immutable'); END;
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
CREATE TRIGGER tasks_closed_messages AFTER UPDATE OF state ON tasks
WHEN NEW.state = 'closed'
BEGIN
    UPDATE messages SET status = 'undeliverable', claim_token = '', claimed_at = 0
    WHERE task_id = NEW.id AND status IN ('queued', 'claimed');
END;
CREATE TRIGGER tasks_state_insert BEFORE INSERT ON tasks
WHEN NEW.state NOT IN ('queued', 'active', 'closed') OR (NEW.state = 'closed') <> (NEW.close_reason IN ('merged', 'reported', 'discarded'))
BEGIN
    SELECT RAISE(ABORT, 'posse: Task state unknown to this database; restart the Posse daemon on the installed posse');
END;
CREATE TRIGGER tasks_state_update BEFORE UPDATE OF state, close_reason ON tasks
WHEN NEW.state NOT IN ('queued', 'active', 'closed') OR (NEW.state = 'closed') <> (NEW.close_reason IN ('merged', 'reported', 'discarded'))
BEGIN
    SELECT RAISE(ABORT, 'posse: Task state unknown to this database; restart the Posse daemon on the installed posse');
END;
CREATE TRIGGER validation_candidates_submission_immutable
BEFORE UPDATE OF task_id, repo, generation, submitted_sha, target_sha, expected_remote_sha,
    refresh, created_at ON validation_candidates
BEGIN SELECT RAISE(ABORT, 'validation candidate submission is immutable'); END;
CREATE TRIGGER validation_fix_rounds_immutable BEFORE UPDATE ON validation_fix_rounds
BEGIN SELECT RAISE(ABORT, 'validation fix round is immutable'); END;
CREATE TRIGGER verdicts_immutable BEFORE UPDATE ON verdicts
BEGIN SELECT RAISE(ABORT, 'Verdict is immutable'); END;
CREATE TRIGGER verdicts_no_delete BEFORE DELETE ON verdicts
BEGIN SELECT RAISE(ABORT, 'Verdict is insert-only'); END;
INSERT INTO goose_db_version(version_id, is_applied, tstamp) VALUES (0, 1, '2026-12-19 00:00:00'), (20261219232812, 1, '2026-12-19 00:00:00');
