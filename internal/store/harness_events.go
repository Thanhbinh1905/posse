package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/url"
	"path/filepath"
	"strings"
	"time"
)

// Hooks only append to an initialized home; they never migrate or back it up.
// A checkpoint can take seconds, so a hook runs one only when the WAL passes
// 200 MB, which means that no other process does it.
func OpenEventStore(home string) (*DB, error) {
	path := filepath.Join(home, "posse.db")
	file := (&url.URL{Scheme: "file", Path: path}).String()
	database, err := sql.Open("sqlite", file+"?mode=rw&_pragma=busy_timeout(200)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)&_pragma=wal_autocheckpoint(50000)&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	database.SetMaxOpenConns(1)
	return &DB{DB: database, Path: path}, nil
}

// DropUnreadPayloads applies the rule of RecordHarnessEvent to old rows. It
// commits small batches and pauses between them, because a hook gives up on the
// write lock after a second.
func (db *DB) DropUnreadPayloads(ctx context.Context) error {
	const kept = `CASE WHEN json_valid(data_json) THEN json_patch('{}',json_object(
 'session_id',CASE WHEN source='codex' AND task_id IS NULL THEN json_extract(data_json,'$.session_id') END,
 'skill',CASE WHEN kind='skill' THEN json_extract(data_json,'$.skill') END,
 'screen',CASE WHEN kind='approval_wait' THEN json_extract(data_json,'$.screen') END)) ELSE '{}' END`
	var last int64
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(MAX(id),0) FROM events`).Scan(&last); err != nil {
		return err
	}
	for id := int64(0); id < last; id += 100 {
		result, err := db.ExecContext(ctx, `UPDATE events SET data_json=`+kept+` WHERE id>? AND id<=?
 AND source IN ('claude','codex','pi','opencode','herdr') AND kind NOT IN ('turn_end','usage_limit','provider_error') AND data_json<>`+kept, id, id+100)
		if err != nil {
			return err
		}
		if changed, err := result.RowsAffected(); err != nil {
			return err
		} else if changed > 0 {
			time.Sleep(10 * time.Millisecond)
		}
	}
	return nil
}

// RecordTaskEvent records a Posse event for the Task: launch_deferred when a
// focused pane held back its launch Brief, worked once Posse delivered it.
func (db *DB) RecordTaskEvent(ctx context.Context, task Task, kind string) error {
	_, err := db.ExecContext(ctx, `INSERT INTO events(received_at,source,kind,project_id,task_id,pane_id,data_json) VALUES(?,'posse',?,?,?,?,'{}')`, time.Now().UnixMilli(), kind, task.ProjectID, task.ID, task.PaneID)
	return err
}

// RecordScreenWait records once per turn that a pane shows a screen which only
// the User can answer.
func (db *DB) RecordScreenWait(ctx context.Context, taskID int64, paneID, screen string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().UnixMilli()
	result, err := tx.ExecContext(ctx, `INSERT INTO events(received_at,source,kind,project_id,task_id,pane_id,data_json)
 SELECT ?, 'posse', 'approval_wait', t.project_id, t.id, ?, json_object('screen', ?) FROM tasks t
 WHERE t.id=? AND NOT EXISTS(SELECT 1 FROM events e WHERE e.task_id=t.id AND e.source='posse' AND e.kind='approval_wait'
  AND json_extract(e.data_json,'$.screen')=?
  AND e.id>COALESCE((SELECT MAX(s.id) FROM events s WHERE s.task_id=t.id AND s.kind IN `+turnRunningSQL+`),0))`, now, paneID, screen, taskID, screen)
	if err != nil {
		return err
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if inserted == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE tasks SET agent_status='waiting', agent_status_since=? WHERE id=?`, now, taskID); err != nil {
		return err
	}
	return tx.Commit()
}

// RecordHarnessEvent stores a hook payload only for the kinds that Posse reads
// back. LeadSession reads the session id from any event of a Codex Lead.
func (db *DB) RecordHarnessEvent(ctx context.Context, source, kind, skill, project, task, pane, payload string) error {
	var projectID, taskID sql.NullInt64
	_ = db.QueryRowContext(ctx, `SELECT id FROM projects WHERE name=?`, project).Scan(&projectID)
	if task != "" && projectID.Valid {
		_ = db.QueryRowContext(ctx, `SELECT id FROM tasks WHERE project_id=? AND seq=?`, projectID, strings.TrimPrefix(task, "t")).Scan(&taskID)
	} else if pane != "" {
		_ = db.QueryRowContext(ctx, `SELECT id, project_id FROM tasks WHERE pane_id=? ORDER BY id DESC LIMIT 1`, pane).Scan(&taskID, &projectID)
		if !taskID.Valid {
			_ = db.QueryRowContext(ctx, `SELECT id FROM projects WHERE lead_pane_id=?`, pane).Scan(&projectID)
		}
	}
	now := time.Now().UnixMilli()
	var kept struct {
		SessionID string `json:"session_id,omitempty"`
		Skill     string `json:"skill,omitempty"`
		Screen    string `json:"screen,omitempty"`
	}
	if !taskID.Valid || kind == "approval_wait" {
		_ = json.Unmarshal([]byte(payload), &kept)
	}
	session := source + ":" + kept.SessionID
	kept.Skill = skill
	if source != "codex" {
		kept.SessionID = ""
	}
	if source != "posse" && kind != "turn_end" && kind != "usage_limit" && kind != "provider_error" {
		data, _ := json.Marshal(kept)
		payload = string(data)
	}
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `INSERT INTO events(received_at,source,kind,project_id,task_id,pane_id,data_json) VALUES(?,?,?,?,?,?,?)`, now, source, kind, projectID, taskID, pane, payload)
	if err != nil {
		return err
	}
	if err := applyHarnessEvent(ctx, tx, result, kind, session, projectID, taskID, now); err != nil {
		return err
	}
	return tx.Commit()
}

func applyHarnessEvent(ctx context.Context, tx *writeTx, result sql.Result, kind, session string, projectID, taskID sql.NullInt64, now int64) error {
	if !projectID.Valid {
		return nil
	}
	if !taskID.Valid {
		switch kind {
		case "turn_end":
			id, err := result.LastInsertId()
			if err != nil {
				return err
			}
			return markInboxSeen(ctx, tx, projectID.Int64, id, now)
		case "exit", "pane_exit":
			return releaseInbox(ctx, tx, projectID.Int64, "")
		case "session_start":
			return releaseInbox(ctx, tx, projectID.Int64, session)
		}
		return nil
	}
	status := map[string]string{"turn_start": "working", "turn_end": "idle", "tool_call": "working", "skill": "working", "approval_wait": "waiting", "exit": "no_agent"}[kind]
	if status == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE tasks SET agent_status=?, agent_status_since=? WHERE id=?`, status, now, taskID)
	return err
}

// ClaimNudge allows one nudge per silent stretch, which starts at the latest
// done, ask or fail, delivered message or launch.
func (db *DB) ClaimNudge(ctx context.Context, source, project, task, pane string) (bool, error) {
	result, err := db.ExecContext(ctx, `INSERT INTO events(received_at,source,kind,project_id,task_id,pane_id,data_json)
 SELECT ?,?,'nudge',t.project_id,t.id,?,'{}' FROM tasks t JOIN projects p ON p.id=t.project_id
 WHERE p.name=? AND t.seq=? AND t.state='active' AND `+currentDeclarationSQL+`=''
 AND NOT EXISTS(SELECT 1 FROM events e WHERE e.task_id=t.id AND e.kind='nudge' AND e.received_at>MAX(
  COALESCE((SELECT MAX(received_at) FROM events WHERE task_id=t.id AND kind IN ('done','ask','fail')),0),
  COALESCE((SELECT MAX(delivered_at) FROM messages WHERE task_id=t.id),0),
  COALESCE((SELECT MAX(created_at) FROM actions WHERE task_id=t.id AND kind IN ('launch','relaunch')),0)))
 AND NOT EXISTS(SELECT 1 FROM messages WHERE task_id=t.id AND status='queued')
 AND NOT EXISTS(SELECT 1 FROM actions WHERE task_id=t.id AND kind='interrupt' AND state='pending')
 AND NOT EXISTS(SELECT 1 FROM events e WHERE e.task_id=t.id AND e.kind='usage_limit'
  AND e.id>(SELECT COALESCE(MAX(s.id),0) FROM events s WHERE s.task_id=t.id AND s.kind IN `+turnRunningSQL+`))`,
		time.Now().UnixMilli(), source, pane, project, strings.TrimPrefix(task, "t"))
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count == 1, err
}

// FailedTurn is a Claude turn that a provider error ended and nothing
// continued yet. Retries counts the prompts since the last turn that ended well.
type FailedTurn struct {
	TaskID, FailedAt int64
	Task, Error, URL string
	Retries          int
}

// FailedTurns returns the failed turns of the Lead, with an empty Task, and of
// the active Tasks without a current declaration.
func (db *DB) FailedTurns(ctx context.Context, projectID int64) ([]FailedTurn, error) {
	rows, err := db.QueryContext(ctx, `SELECT COALESCE(t.id,0), COALESCE('t'||t.seq,''), f.received_at, json_extract(f.data_json,'$.error'), COALESCE(json_extract(f.data_json,'$.url'),''),
 (SELECT COUNT(*) FROM events r WHERE r.project_id=f.project_id AND r.task_id IS f.task_id AND r.kind='turn_retry'
  AND r.id>COALESCE((SELECT MAX(o.id) FROM events o WHERE o.project_id=f.project_id AND o.task_id IS f.task_id AND o.kind IN ('turn_end','nudge','session_start')),0))
FROM events f LEFT JOIN tasks t ON t.id=f.task_id
WHERE f.project_id=? AND f.source='claude' AND f.kind='provider_error' AND (f.task_id IS NULL OR t.state='active' AND `+currentDeclarationSQL+`='')
 AND NOT EXISTS(SELECT 1 FROM events n WHERE n.project_id=f.project_id AND n.task_id IS f.task_id AND n.id>f.id AND n.kind<>'unknown')`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var turns []FailedTurn
	for rows.Next() {
		var turn FailedTurn
		if err := rows.Scan(&turn.TaskID, &turn.Task, &turn.FailedAt, &turn.Error, &turn.URL, &turn.Retries); err != nil {
			return nil, err
		}
		turns = append(turns, turn)
	}
	return turns, rows.Err()
}
