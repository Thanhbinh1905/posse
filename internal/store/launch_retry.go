package store

import (
	"context"
	"time"
)

const maxLaunchRetryDelay = time.Minute

func (db *DB) RequeueLaunch(ctx context.Context, action Action, cause error) error {
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := setStateTx(ctx, tx, action.TaskID, StateActive, StateQueued, ""); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE tasks SET branch='',worktree_path='' WHERE id=?`, action.TaskID); err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	result, err := tx.ExecContext(ctx, `UPDATE actions SET state='failed',payload_json=json_object('error',?),updated_at=?,finished_at=? WHERE id=? AND owner_pid=? AND state='pending'`, cause.Error(), now, now, action.ID, action.ProcessID)
	if err != nil {
		return err
	}
	if changed, err := result.RowsAffected(); err != nil {
		return err
	} else if changed != 1 {
		return ErrActionOwned
	}
	return tx.Commit()
}

type LaunchRetry struct {
	Failures int
	At       time.Time
	Cause    string
}

func (db *DB) LaunchRetry(ctx context.Context, taskID int64) (LaunchRetry, error) {
	var retry LaunchRetry
	var last int64
	err := db.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(MAX(finished_at),0),
 COALESCE((SELECT json_extract(payload_json,'$.error') FROM actions WHERE task_id=?1 AND kind='launch' AND state='failed' ORDER BY id DESC LIMIT 1),'')
 FROM actions WHERE task_id=?1 AND kind='launch' AND state='failed'`, taskID).Scan(&retry.Failures, &last, &retry.Cause)
	if err != nil || retry.Failures == 0 {
		return retry, err
	}
	delay := min(time.Second<<min(retry.Failures, 10), maxLaunchRetryDelay)
	retry.At = time.UnixMilli(last).Add(delay)
	return retry, nil
}
