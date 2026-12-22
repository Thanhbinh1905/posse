package store

import (
	"context"
	"encoding/json"
	"time"
)

// QueueMessageOnce queues body for an active Task unless the Task already
// has a message with the same body.
func (db *DB) QueueMessageOnce(ctx context.Context, taskID int64, body string) error {
	_, err := db.ExecContext(ctx, `INSERT INTO messages(task_id, body, created_at, status, wait_for_idle)
SELECT ?, ?, ?, 'queued', 1 WHERE EXISTS(SELECT 1 FROM tasks WHERE id=? AND state='active')
AND NOT EXISTS(SELECT 1 FROM messages WHERE task_id=? AND body=?)`, taskID, body, time.Now().UnixMilli(), taskID, taskID, body)
	return err
}

// CreateNoticeOnce inserts the Notice unless the Task already has one of its
// kind with this once_key.
func (db *DB) CreateNoticeOnce(ctx context.Context, notice Notice, key string) error {
	var data map[string]any
	if err := json.Unmarshal([]byte(notice.DataJSON), &data); err != nil && notice.DataJSON != "" {
		return err
	}
	if data == nil {
		data = map[string]any{}
	}
	data["once_key"] = key
	encoded, err := json.Marshal(data)
	if err != nil {
		return err
	}
	notice.DataJSON = string(encoded)
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM inbox WHERE task_id=? AND kind=? AND json_extract(data_json,'$.once_key')=?)`, notice.TaskID, notice.Kind, key).Scan(&exists); err != nil || exists {
		return err
	}
	if err := insertNoticeTx(ctx, tx, notice); err != nil {
		return err
	}
	return tx.Commit()
}

func (db *DB) NoticeOnceExists(ctx context.Context, taskID int64, kind, key string) (bool, error) {
	var exists bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM inbox WHERE task_id=? AND kind=? AND json_extract(data_json,'$.once_key')=?)`, taskID, kind, key).Scan(&exists)
	return exists, err
}
