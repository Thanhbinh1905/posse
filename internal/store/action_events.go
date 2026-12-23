package store

import (
	"context"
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
	if _, err = tx.ExecContext(ctx, `INSERT INTO inbox(project_id,task_id,kind,summary,data_json,created_at)
 SELECT e.project_id,e.task_id,'task_exited',t.title || ': Worker exited',
 json_object('event_id',e.id,'task_launches',t.launches),?
 FROM events e JOIN tasks t ON t.id=e.task_id
 WHERE e.project_id=? AND e.applied_at=0 AND e.kind IN ('exit','pane_exit') AND e.action_id IS NULL
 AND e.pane_id=t.pane_id AND t.state='active' AND NOT (EXISTS(SELECT 1 FROM task_members r WHERE r.task_id=t.id AND r.state='merged') AND NOT EXISTS(SELECT 1 FROM task_members r WHERE r.task_id=t.id AND r.state NOT IN ('merged','unchanged'))) AND NOT `+currentDoneSQL+`
 AND NOT EXISTS(SELECT 1 FROM inbox n WHERE n.task_id=t.id AND n.kind='task_exited'
 AND json_extract(n.data_json,'$.task_launches')=t.launches)
 AND e.id=(SELECT MIN(first.id) FROM events first WHERE first.task_id=e.task_id AND first.pane_id=e.pane_id
 AND first.applied_at=0 AND first.action_id IS NULL AND first.kind IN ('exit','pane_exit'))`, now, projectID); err != nil {
		return err
	}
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

// SettleExitNotices marks the Task's unread exit Notices read once a new Worker
// runs.
func (db *DB) SettleExitNotices(ctx context.Context, taskID int64) error {
	_, err := db.ExecContext(ctx, `UPDATE inbox SET acked_at=? WHERE task_id=? AND kind='task_exited' AND acked_at IS NULL`, time.Now().UnixMilli(), taskID)
	return err
}

// KeyExitNotices gives the exit Notices a failed restore already has its
// once_key, so that CreateNoticeOnce adds no second one. They are dated after
// the relaunch, which is where the Task's failure reason is read from.
func (db *DB) KeyExitNotices(ctx context.Context, taskID int64, key string, since int64) error {
	_, err := db.ExecContext(ctx, `UPDATE inbox SET data_json=json_set(data_json,'$.once_key',?),created_at=? WHERE task_id=? AND kind='task_exited' AND (acked_at IS NULL OR acked_at>=? OR json_extract(data_json,'$.once_key')=?)`, key, time.Now().UnixMilli(), taskID, since, key)
	return err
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
	_, err := tx.ExecContext(ctx, `INSERT INTO inbox(project_id,task_id,kind,summary,data_json,created_at)
 SELECT project_id,task_id,'posse_error',?,json_object('action_id',id,'command',command),? FROM actions a WHERE id=? AND `+condition+`
 AND NOT EXISTS(SELECT 1 FROM inbox n WHERE n.kind='posse_error' AND n.task_id=a.task_id AND json_extract(n.data_json,'$.command')=a.command
 AND n.created_at>=COALESCE((SELECT MAX(d.finished_at) FROM actions d WHERE d.task_id=a.task_id AND d.state='done'),0))`, cause.Error(), now, actionID)
	return err
}
