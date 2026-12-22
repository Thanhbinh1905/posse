package store

import (
	"context"
	"encoding/json"
	"time"
)

// CreatePROpenedNoticeOnce records one opened Notice for each observed PR head.
func (db *DB) CreatePROpenedNoticeOnce(ctx context.Context, projectID, taskID int64, summary, url, sha string) (bool, error) {
	dataJSON, err := json.Marshal(struct {
		URL     string `json:"url"`
		HeadSHA string `json:"head_sha"`
	}{URL: url, HeadSHA: sha})
	if err != nil {
		return false, err
	}
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM inbox WHERE project_id=? AND task_id=? AND kind='pr_opened' AND json_valid(data_json) AND json_extract(data_json, '$.url')=? AND json_extract(data_json, '$.head_sha')=?)`, projectID, taskID, url, sha).Scan(&exists); err != nil || exists {
		return false, err
	}
	if err := insertNoticeTx(ctx, tx, Notice{ProjectID: projectID, TaskID: taskID, Kind: "pr_opened", Summary: summary, DataJSON: string(dataJSON), CreatedAt: time.Now().UnixMilli()}); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

func (db *DB) WasPublishedHead(ctx context.Context, taskID int64, repo, sha string) (bool, error) {
	var found bool
	err := db.QueryRowContext(ctx, `SELECT COALESCE((SELECT json_extract(payload_json,'$.head_sha') FROM actions WHERE task_id=? AND command='publish' AND json_extract(payload_json,'$.repo')=? ORDER BY id DESC LIMIT 1)=?,0)`, taskID, repo, sha).Scan(&found)
	return found, err
}
