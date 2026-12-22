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
	result, err := db.ExecContext(ctx, `INSERT INTO inbox(project_id, task_id, kind, summary, data_json, created_at)
		SELECT ?, ?, 'pr_opened', ?, ?, ?
		WHERE NOT EXISTS (
			SELECT 1 FROM inbox
			WHERE project_id=? AND task_id=? AND kind='pr_opened' AND json_valid(data_json)
			AND json_extract(data_json, '$.url')=? AND json_extract(data_json, '$.head_sha')=?
		)`, projectID, taskID, capNoticeSummary(summary, noticeTaskSeq(ctx, db, taskID)), string(dataJSON), time.Now().UnixMilli(), projectID, taskID, url, sha)
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	return rows > 0, err
}

func (db *DB) WasPublishedHead(ctx context.Context, taskID int64, repo, sha string) (bool, error) {
	var found bool
	err := db.QueryRowContext(ctx, `SELECT COALESCE((SELECT json_extract(payload_json,'$.head_sha') FROM actions WHERE task_id=? AND command='publish' AND json_extract(payload_json,'$.repo')=? ORDER BY id DESC LIMIT 1)=?,0)`, taskID, repo, sha).Scan(&found)
	return found, err
}
