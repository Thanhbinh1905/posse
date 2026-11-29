package store

import (
	"context"
	"time"
)

func (db *DB) RecordReclaimerItemApplied(ctx context.Context, projectID, taskID int64, itemKey string) error {
	_, err := db.ExecContext(ctx, `INSERT INTO reclaimer_applied_items(project_id,task_id,item_key,applied_at) VALUES(?,?,?,?) ON CONFLICT(project_id,task_id,item_key) DO NOTHING`, projectID, taskID, itemKey, time.Now().UnixMilli())
	return err
}
