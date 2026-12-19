package store

import (
	"context"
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
	result, err := db.ExecContext(ctx, `INSERT INTO notices(project_id,task_id,kind,summary,data_json,created_at) SELECT ?,?,?,?,json_set(?,'$.once_key',?),?
WHERE NOT EXISTS(SELECT 1 FROM notices WHERE task_id=? AND kind=? AND json_extract(data_json,'$.once_key')=?)`,
		notice.ProjectID, notice.TaskID, notice.Kind, notice.Summary, notice.DataJSON, key, notice.CreatedAt, notice.TaskID, notice.Kind, key)
	if err != nil {
		return err
	}
	if created, err := result.RowsAffected(); err != nil || created == 0 {
		return err
	}
	return db.PersistProject(ctx, notice.ProjectID)
}

func (db *DB) NoticeOnceExists(ctx context.Context, taskID int64, kind, key string) (bool, error) {
	var exists bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM notices WHERE task_id=? AND kind=? AND json_extract(data_json,'$.once_key')=?)`, taskID, kind, key).Scan(&exists)
	return exists, err
}
