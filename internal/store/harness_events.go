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
func OpenEventStore(home string) (*DB, error) {
	path := filepath.Join(home, "posse.db")
	file := (&url.URL{Scheme: "file", Path: path}).String()
	database, err := sql.Open("sqlite", file+"?mode=rw&_pragma=busy_timeout(200)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)")
	if err != nil {
		return nil, err
	}
	database.SetMaxOpenConns(1)
	return &DB{DB: database, Path: path}, nil
}

// RecordTaskEvent records a Posse event for the Task: launch_deferred when a
// focused pane held back its launch Brief, worked once Posse delivered it.
func (db *DB) RecordTaskEvent(ctx context.Context, task Task, kind string) error {
	_, err := db.ExecContext(ctx, `INSERT INTO events(received_at,source,name,kind,project_id,task_id,pane_id,data_json) VALUES(?,'posse',?,?,?,?,?,'{}')`, time.Now().UnixMilli(), kind, kind, task.ProjectID, task.ID, task.PaneID)
	return err
}

func (db *DB) RecordHarnessEvent(ctx context.Context, source, name, kind, skill, project, task, pane, payload string) error {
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
	result, err := db.ExecContext(ctx, `INSERT INTO events(received_at,source,name,kind,project_id,task_id,pane_id,data_json) VALUES(?,?,?,?,?,?,?,?)`, now, source, name, kind, projectID, taskID, pane, payload)
	if err != nil || !projectID.Valid {
		return err
	}
	if !taskID.Valid {
		switch kind {
		case "turn_end":
			id, err := result.LastInsertId()
			if err != nil {
				return err
			}
			return markInboxSeen(ctx, db, projectID.Int64, id, now)
		case "exit", "pane_exit":
			return db.ReleaseInbox(ctx, projectID.Int64, "")
		case "session_start":
			var start struct {
				SessionID string `json:"session_id"`
			}
			_ = json.Unmarshal([]byte(payload), &start)
			return db.ReleaseInbox(ctx, projectID.Int64, source+":"+start.SessionID)
		}
		return nil
	}
	if kind == "skill" {
		return db.RecordTaskSkillUse(ctx, taskID.Int64, skill)
	}
	status := map[string]string{"turn_start": "working", "turn_end": "idle", "approval_wait": "waiting", "exit": "no_agent"}[kind]
	if status != "" {
		_, err = db.ExecContext(ctx, `UPDATE tasks SET agent_status=?, agent_status_since=? WHERE id=?`, status, now, taskID)
	}
	return err
}
