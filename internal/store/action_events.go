package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"
)

// ApplyActionEvents attributes exits before publishing outcomes. The transaction
// also covers the cursor, so a daemon restart cannot publish an exit twice.
func (db *DB) ApplyActionEvents(ctx context.Context, projectID int64) error {
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().UnixMilli()
	if _, err = tx.ExecContext(ctx, `UPDATE events SET action_id=(
 SELECT a.id FROM actions a WHERE a.task_id=events.task_id
 AND a.kind IN ('close','relaunch','interrupt') AND a.created_at<=events.received_at
 AND (a.state='pending' OR a.finished_at>=events.received_at-60000)
 ORDER BY (a.state='pending') DESC,a.id DESC LIMIT 1)
 WHERE project_id=? AND applied_at=0 AND kind IN ('exit','pane_exit')`, projectID); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT e.project_id,e.task_id,t.title || ': Worker exited',json_object('event_id',e.id,'task_launches',t.launches)
FROM events e JOIN tasks t ON t.id=e.task_id
WHERE e.project_id=? AND e.applied_at=0 AND e.kind IN ('exit','pane_exit') AND e.action_id IS NULL
AND e.pane_id=t.pane_id AND t.state='active' AND NOT (EXISTS(SELECT 1 FROM task_members r WHERE r.task_id=t.id AND r.state='merged') AND NOT EXISTS(SELECT 1 FROM task_members r WHERE r.task_id=t.id AND r.state NOT IN ('merged','unchanged'))) AND NOT `+currentDoneSQL+`
AND NOT EXISTS(SELECT 1 FROM inbox n WHERE n.task_id=t.id AND n.kind='task_exited' AND json_extract(n.data_json,'$.task_launches')=t.launches)
AND e.id=(SELECT MIN(first.id) FROM events first WHERE first.task_id=e.task_id AND first.pane_id=e.pane_id AND first.applied_at=0 AND first.action_id IS NULL AND first.kind IN ('exit','pane_exit'))`, projectID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var notice Notice
		if err := rows.Scan(&notice.ProjectID, &notice.TaskID, &notice.Summary, &notice.DataJSON); err != nil {
			rows.Close()
			return err
		}
		notice.Kind, notice.CreatedAt = "task_exited", now
		if err := insertNoticeTx(ctx, tx, notice); err != nil {
			rows.Close()
			return err
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if _, err = tx.ExecContext(ctx, `UPDATE actions SET state='done',finished_at=?
 WHERE project_id=? AND kind='interrupt' AND state='pending' AND
 (updated_at<=? OR EXISTS(SELECT 1 FROM events e WHERE e.task_id=actions.task_id AND e.kind='turn_end' AND e.received_at>=actions.updated_at))`, now, projectID, now-10000); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE events SET applied_at=? WHERE project_id=? AND applied_at=0`, now, projectID); err != nil {
		return err
	}
	return tx.Commit()
}

func (db *DB) RetryAction(ctx context.Context, action Action, cause error) error {
	now := time.Now().UnixMilli()
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE actions SET attempts=attempts+1,owner_pid=0,updated_at=?,
 state=CASE WHEN attempts<2 THEN 'pending' WHEN kind='merge' AND EXISTS(SELECT 1 FROM task_members r
 WHERE r.task_id=actions.task_id AND r.state='merged') THEN 'partial' ELSE 'failed' END,
 finished_at=CASE WHEN attempts>=2 THEN ? ELSE 0 END WHERE id=? AND owner_pid=? AND state='pending'`, now, now, action.ID, action.ProcessID)
	if err != nil {
		return err
	}
	if changed, err := result.RowsAffected(); err != nil || changed == 0 {
		return err
	}
	if err = insertActionError(ctx, tx, action.ID, cause, now, `a.state IN ('failed','partial')`); err != nil {
		return err
	}
	return tx.Commit()
}

// FailAction ends an action whose command failed in the foreground. The third
// failed action of a Task and command in a row raises one posse_error Notice.
func (db *DB) FailAction(ctx context.Context, action Action, cause error) error {
	now := time.Now().UnixMilli()
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `UPDATE actions SET state='failed',owner_pid=0,updated_at=?,finished_at=? WHERE id=? AND owner_pid=? AND state='pending'`, now, now, action.ID, action.ProcessID); err != nil {
		return err
	}
	if err = insertActionError(ctx, tx, action.ID, cause, now, `(SELECT COUNT(*) FROM actions f WHERE f.task_id=a.task_id AND f.command=a.command AND f.state='failed'
 AND f.finished_at>COALESCE((SELECT MAX(d.finished_at) FROM actions d WHERE d.task_id=a.task_id AND d.state='done'),0))>=3`); err != nil {
		return err
	}
	return tx.Commit()
}

// insertActionError raises one posse_error per Task and command until an
// action of that Task finishes.
func insertActionError(ctx context.Context, tx *writeTx, actionID int64, cause error, now int64, condition string) error {
	var seq int
	if err := tx.QueryRowContext(ctx, `SELECT t.seq FROM tasks t JOIN actions a ON a.task_id=t.id WHERE a.id=?`, actionID).Scan(&seq); err != nil {
		return err
	}
	var projectID, taskID int64
	var command string
	err := tx.QueryRowContext(ctx, `SELECT project_id,task_id,command FROM actions WHERE id=? AND `+condition, actionID).Scan(&projectID, &taskID, &command)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM inbox n WHERE n.kind='posse_error' AND n.task_id=? AND json_extract(n.data_json,'$.command')=? AND n.created_at>=COALESCE((SELECT MAX(d.finished_at) FROM actions d WHERE d.task_id=? AND d.state='done'),0))`, taskID, command, taskID).Scan(&exists); err != nil || exists {
		return err
	}
	data, err := json.Marshal(map[string]any{"action_id": actionID, "command": command})
	if err != nil {
		return err
	}
	return insertNoticeTx(ctx, tx, Notice{ProjectID: projectID, TaskID: taskID, Kind: "posse_error", Summary: cause.Error(), DataJSON: string(data), CreatedAt: now})
}
