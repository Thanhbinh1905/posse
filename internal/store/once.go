package store

import (
	"context"
	"time"
)

// QueueMessageOnce queues body for an active Task unless the same body is
// still pending, or was delivered after the latest done.
func (db *DB) QueueMessageOnce(ctx context.Context, taskID int64, body string) error {
	_, err := db.ExecContext(ctx, `INSERT INTO messages(task_id, body, created_at, status, wait_for_idle)
SELECT ?, ?, ?, 'queued', 1 WHERE EXISTS(SELECT 1 FROM tasks WHERE id=? AND state='active')
AND NOT EXISTS(SELECT 1 FROM messages WHERE task_id=? AND body=? AND (status NOT IN ('delivered','abandoned_at_teardown')
OR delivered_at>(SELECT MAX(received_at) FROM events WHERE task_id=? AND kind='done')))`, taskID, body, time.Now().UnixMilli(), taskID, taskID, body, taskID)
	return err
}

// CreateNoticeOnce inserts the Notice unless the Task already has one of its
// kind with this once_key.
func (db *DB) CreateNoticeOnce(ctx context.Context, notice Notice, key string) error {
	_, err := db.ExecContext(ctx, `INSERT INTO inbox(project_id,task_id,kind,summary,data_json,created_at) SELECT ?,?,?,?,json_set(?,'$.once_key',?),?
WHERE NOT EXISTS(SELECT 1 FROM inbox WHERE task_id=? AND kind=? AND json_extract(data_json,'$.once_key')=?)`,
		notice.ProjectID, notice.TaskID, notice.Kind, notice.Summary, notice.DataJSON, key, notice.CreatedAt, notice.TaskID, notice.Kind, key)
	return err
}

func (db *DB) NoticeOnceExists(ctx context.Context, taskID int64, kind, key string) (bool, error) {
	var exists bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM inbox WHERE task_id=? AND kind=? AND json_extract(data_json,'$.once_key')=?)`, taskID, kind, key).Scan(&exists)
	return exists, err
}
