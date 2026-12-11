package store

import (
	"context"
	"time"
)

func (db *DB) RecordReclaimerItemApplied(ctx context.Context, projectID, taskID int64, itemKey string) error {
	_, err := db.ExecContext(ctx, `INSERT INTO reclaimer_applied_items(project_id,task_id,item_key,applied_at) VALUES(?,?,?,?) ON CONFLICT(project_id,task_id,item_key) DO NOTHING`, projectID, taskID, itemKey, time.Now().UnixMilli())
	return err
}

func (db *DB) ReclaimerItemApplied(ctx context.Context, projectID, taskID int64, itemKey string) (bool, error) {
	var applied bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM reclaimer_applied_items WHERE project_id=? AND task_id=? AND item_key=?)`, projectID, taskID, itemKey).Scan(&applied)
	return applied, err
}
