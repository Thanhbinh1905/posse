package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
)

// CutoverSourceVersion is the only pre-baseline schema the importer reads.
const CutoverSourceVersion int64 = 20261219232812

func PreBaseline(version int64) bool {
	return version > 0 && version < baselineMigrationVersion
}

// ImportedTables lists, in import order, the tables the importer fills.
var ImportedTables = []string{"projects", "members", "tasks", "task_members", "actions", "events", "messages", "decisions", "inbox", "deliveries"}

// SchemaVersionAt reads the schema version of the database file at path
// without migrating it.
func SchemaVersionAt(ctx context.Context, path string) (int64, error) {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	database, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: path}).String()+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return 0, err
	}
	defer database.Close()
	return (&DB{DB: database}).SchemaVersion(ctx)
}

// ArchiveDatabase checkpoints the database at path and copies it with VACUUM
// INTO to archive, read-only. No process has opened the copy.
func ArchiveDatabase(ctx context.Context, path, archive string) error {
	database, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: path}).String()+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return err
	}
	database.SetMaxOpenConns(1)
	if _, err := database.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		return errors.Join(fmt.Errorf("checkpoint %s: %w", path, err), database.Close())
	}
	if _, err := database.ExecContext(ctx, `VACUUM INTO ?`, archive); err != nil {
		_ = os.Remove(archive)
		return errors.Join(fmt.Errorf("archive %s: %w", path, err), database.Close())
	}
	if err := database.Close(); err != nil {
		return err
	}
	return os.Chmod(archive, 0o444)
}

func TableCounts(ctx context.Context, path string) (map[string]int64, error) {
	database, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: path}).String()+"?mode=ro&immutable=1")
	if err != nil {
		return nil, err
	}
	defer database.Close()
	rows, err := database.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		return nil, err
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return nil, err
		}
		tables = append(tables, name)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	counts := make(map[string]int64, len(tables))
	for _, table := range tables {
		var count int64
		if err := database.QueryRowContext(ctx, `SELECT COUNT(*) FROM "`+strings.ReplaceAll(table, `"`, `""`)+`"`).Scan(&count); err != nil {
			return nil, err
		}
		counts[table] = count
	}
	return counts, nil
}

// importSQL copies the open state of an archive at CutoverSourceVersion into
// a baseline database. Row ids are kept, so references between rows hold. It
// moves every Project and Member, open Tasks and the closed Review Tasks of
// open Tasks, and for those Tasks: their members, events, Decisions that are
// not obsolete and the Notices they came from, messages still to deliver or
// delivered, PR observations, and actions that did not fail unless an event
// names them.
var importSQL = []string{
	`CREATE TEMP TABLE kept_tasks AS SELECT id FROM old.tasks WHERE state <> 'closed'
	 UNION SELECT id FROM old.tasks WHERE type = 'review' AND reviews_task_id IN (SELECT id FROM old.tasks WHERE state <> 'closed')`,
	`INSERT INTO projects(id, name, root, kind, herdr_workspace_id, lead_pane_id, lead_label, lead_absent_since,
	   lead_launches, lead_harness, lead_session, status, down_at, next_seq, created_at, last_activity_at)
	 SELECT p.id, p.name, p.root, p.kind, p.herdr_workspace_id, p.lead_pane_id, p.lead_label, p.lead_absent_since,
	   p.lead_launches, COALESCE(r.lead_agent_kind, ''), COALESCE(r.lead_agent_session, ''), p.status, p.down_at,
	   COALESCE((SELECT MAX(seq) FROM old.tasks t WHERE t.project_id = p.id), 0) + 1, p.created_at, p.last_activity_at
	 FROM old.projects p LEFT JOIN old.project_runtime r ON r.project_id = p.id`,
	`INSERT INTO members(project_id, name, path, default_branch, origin_host, status, created_at, updated_at)
	 SELECT project_id, name, path, default_branch, origin_host, status, created_at, updated_at FROM old.project_repos
	 UNION ALL
	 SELECT id, name, '.', default_branch, '', 'active', created_at, last_activity_at FROM old.projects WHERE kind = 'repo'`,
	`INSERT INTO tasks(id, project_id, seq, type, reviews_task_id, title, state, close_reason, profile, harness, model, skills_json, dispatch_rule,
	   autonomy_review, autonomy_land, plan_json, plan_revision, queue_priority, branch, worktree_path,
	   herdr_workspace_id, pane_id, pane_label, short_name, agent_name, agent_session, agent_session_kind,
	   agent_server_started_at, agent_status, agent_status_since, agent_absent_since, launches, pr_title,
	   last_worktree_hash, last_progress_at, report_kind, report_digest, report_manifest_json,
	   containment_marker, created_at, updated_at)
	 SELECT id, project_id, seq, type, CASE WHEN reviews_task_id IN (SELECT id FROM kept_tasks) THEN reviews_task_id END, title, state, close_reason,
	   profile, harness, model, skills_json, dispatch_rule,
	   autonomy_review, autonomy_land, plan_json, plan_revision, queue_priority, branch, worktree_path,
	   herdr_workspace_id, pane_id, pane_label, short_name, agent_name, agent_session, agent_session_kind,
	   agent_server_started_at, agent_status, agent_status_since, agent_absent_since, launches, pr_title,
	   last_worktree_hash, last_progress_at, report_kind, report_digest, report_manifest_json,
	   containment_marker, created_at, updated_at
	 FROM old.tasks WHERE id IN (SELECT id FROM kept_tasks) ORDER BY id`,
	`INSERT INTO task_members(id, task_id, repo, worktree_path, base_ref, target_branch, landing_mode, state, gated_sha, pr_url, landed_ref, updated_at)
	 SELECT id, task_id, repo, worktree_path, base_ref, target_branch, landing_mode, state, gated_sha, pr_url, landed_ref, updated_at
	 FROM old.task_repos WHERE task_id IN (SELECT id FROM kept_tasks)`,
	`INSERT INTO task_members(task_id, repo, worktree_path, base_ref, target_branch, landing_mode, state, gated_sha, pr_url, landed_ref, updated_at)
	 SELECT t.id, p.name, t.worktree_path, t.base_ref, t.target_branch, t.landing_mode,
	   CASE WHEN t.landed_ref <> '' THEN 'merged' WHEN t.gated_sha <> '' THEN 'gated' ELSE 'open' END,
	   t.gated_sha, t.pr_url, t.landed_ref, t.updated_at
	 FROM old.tasks t JOIN old.projects p ON p.id=t.project_id WHERE p.kind='repo' AND t.id IN (SELECT id FROM kept_tasks)`,
	`INSERT INTO task_members(task_id, repo, worktree_path, base_ref, target_branch, landing_mode, state, updated_at)
	 SELECT t.id, json_extract(m.value, '$.name'), '', json_extract(m.value, '$.base'), json_extract(m.value, '$.target'),
	   json_extract(m.value, '$.delivery'), 'open', t.updated_at
	 FROM old.tasks t JOIN old.projects p ON p.id=t.project_id
	 JOIN json_each(CASE WHEN json_valid(t.plan_json) THEN COALESCE(json_extract(t.plan_json, '$.execution.members'), '[]') ELSE '[]' END) m
	 WHERE p.kind='workspace' AND t.state='queued' AND t.id IN (SELECT id FROM kept_tasks)
	 AND NOT EXISTS (SELECT 1 FROM task_members r WHERE r.task_id=t.id AND r.repo=json_extract(m.value, '$.name'))`,
	`INSERT INTO actions(id, project_id, task_id, command, state, step, owner_pid, owner_boot_id, owner_start_time, payload_json, attempts,
	   created_at, updated_at, finished_at)
	 SELECT id, project_id, task_id, command, state, step, owner_pid, owner_boot_id, owner_start_time, payload_json, attempts,
	   created_at, updated_at, finished_at
	 FROM old.actions WHERE task_id IN (SELECT id FROM kept_tasks)
	   AND (state <> 'failed' OR id IN (SELECT action_id FROM old.events WHERE task_id IN (SELECT id FROM kept_tasks)))`,
	// The Signal migration kept a declaration's note in events.name; new
	// declarations keep it in data_json, which TaskSignals strips again.
	`INSERT INTO events(id, project_id, task_id, source, kind, pane_id, data_json, action_id, applied_at, received_at)
	 SELECT id, project_id, task_id, source, kind, pane_id,
	   CASE WHEN kind IN ('done', 'ask', 'fail') AND name <> '' AND json_valid(data_json) AND json_type(data_json, '$.note') IS NULL
	     THEN json_set(data_json, '$.note', name) ELSE data_json END,
	   action_id, applied_at, received_at
	 FROM old.events WHERE task_id IN (SELECT id FROM kept_tasks) ORDER BY id`,
	`INSERT INTO messages(id, task_id, body, status, wait_for_idle, claim_token, claimed_at, created_at, delivered_at)
	 SELECT id, task_id, body, status, wait_for_idle, claim_token, claimed_at, created_at, delivered_at
	 FROM old.messages WHERE task_id IN (SELECT id FROM kept_tasks) AND status NOT IN ('withdrawn', 'undeliverable', 'abandoned_at_teardown')`,
	`INSERT INTO decisions(id, project_id, task_id, origin, kind, question, options_json, answer, user_quote, answer_actor,
	   answer_reason, obsolete_reason, created_at, answered_at, obsolete_at)
	 SELECT id, project_id, task_id, origin, kind, question, options_json, answer, user_quote, answer_actor,
	   answer_reason, obsolete_reason, created_at, answered_at, obsolete_at
	 FROM old.decisions WHERE task_id IN (SELECT id FROM kept_tasks) AND obsolete_at = 0`,
	`INSERT INTO inbox(id, project_id, task_id, kind, summary, data_json, claim_token, claim_session, claimed_at, command_notified_at,
	   created_at, delivered_at, acked_at)
	 SELECT id, project_id, task_id, kind, summary, data_json, claim_token, claim_session, claimed_at, command_notified_at,
	   created_at, delivered_at, acked_at
	 FROM old.notices WHERE 'notice:' || id IN (SELECT origin FROM decisions)`,
	`INSERT INTO deliveries(id, project_id, task_id, repo, pr_url, head_sha, state, checks, review, mergeable, merge_commit, observed_at)
	 SELECT o.id, o.project_id, o.task_id, CASE WHEN p.kind='repo' THEN p.name ELSE o.repo END, o.pr_url, o.head_sha, o.state, o.checks, o.review, o.mergeable, o.merge_commit, o.observed_at
	 FROM old.pr_observations o JOIN old.projects p ON p.id=o.project_id WHERE o.task_id IN (SELECT id FROM kept_tasks)`,
	`DROP TABLE kept_tasks`,
}

// ImportArchive fills the baseline database at next from archive, which must
// be at CutoverSourceVersion, in one transaction, and returns the imported row
// count per table.
func ImportArchive(ctx context.Context, archive, next string) (map[string]int64, error) {
	version, err := SchemaVersionAt(ctx, archive)
	if err != nil {
		return nil, err
	}
	if version != CutoverSourceVersion {
		return nil, &LegacySchemaError{Version: version}
	}
	db, err := OpenAt(next)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	source := (&url.URL{Scheme: "file", Path: archive}).String() + "?mode=ro&immutable=1"
	if _, err := conn.ExecContext(ctx, `ATTACH DATABASE ? AS old`, source); err != nil {
		return nil, fmt.Errorf("attach archive: %w", err)
	}
	defer conn.ExecContext(context.WithoutCancel(ctx), `DETACH DATABASE old`)
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	for _, statement := range importSQL {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return nil, fmt.Errorf("import: %w: %s", err, strings.Fields(statement)[0:3])
		}
	}
	counts := make(map[string]int64, len(ImportedTables))
	for _, table := range ImportedTables {
		var count int64
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table).Scan(&count); err != nil {
			return nil, err
		}
		counts[table] = count
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return counts, nil
}
