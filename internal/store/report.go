package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"
)

func (db *DB) SaveTaskFiles(ctx context.Context, taskID int64, files map[string][]byte) error {
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for path, contents := range files {
		if _, err := tx.ExecContext(ctx, `INSERT INTO task_files(task_id,path,contents) VALUES(?,?,?) ON CONFLICT(task_id,path) DO UPDATE SET contents=excluded.contents`, taskID, path, contents); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (db *DB) TaskFiles(ctx context.Context, taskID int64) (map[string][]byte, error) {
	rows, err := db.QueryContext(ctx, `SELECT path,contents FROM task_files WHERE task_id=? ORDER BY path`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	files := map[string][]byte{}
	for rows.Next() {
		var path string
		var contents []byte
		if err := rows.Scan(&path, &contents); err != nil {
			return nil, err
		}
		files[path] = contents
	}
	return files, rows.Err()
}

// DeleteExpiredTaskData deletes the files and harness events of Tasks closed
// before the given time. It keeps the event kinds that `posse status` reads.
func (db *DB) DeleteExpiredTaskData(ctx context.Context, projectID, before int64) error {
	const expired = `task_id IN (SELECT id FROM tasks WHERE project_id=? AND state='closed' AND updated_at<=?)`
	if _, err := db.ExecContext(ctx, `DELETE FROM task_files WHERE `+expired, projectID, before); err != nil {
		return err
	}
	_, err := db.ExecContext(ctx, `DELETE FROM events WHERE `+expired+` AND kind NOT IN ('done','ask','fail','skill','review_started','usage','greenhouse_usage','changed_lines')`, projectID, before)
	return err
}

func (db *DB) RecordReportBundle(ctx context.Context, taskID int64, digest, manifestJSON string) error {
	if manifestJSON == "" || digest != reportManifestDigest(manifestJSON) {
		return fmt.Errorf("report bundle digest must be the SHA-256 of its manifest")
	}
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var taskType, state, currentDigest, currentManifest string
	if err := tx.QueryRowContext(ctx, `SELECT type,state,report_digest,report_manifest_json FROM tasks WHERE id=?`, taskID).Scan(&taskType, &state, &currentDigest, &currentManifest); err != nil {
		return err
	}
	if taskType != "research" || State(state) == StateQueued {
		return fmt.Errorf("report bundle can only be finalized for a reported Research Task")
	}
	if currentDigest != "" {
		if currentDigest != digest || currentManifest != manifestJSON {
			return fmt.Errorf("report bundle is immutable; the finalized Report or attachments have changed")
		}
		return tx.Commit()
	}
	if State(state) != StateActive {
		return fmt.Errorf("cannot finalize a Report bundle for a closed Research Task")
	}
	if _, err := tx.ExecContext(ctx, `UPDATE tasks SET report_digest=?,report_manifest_json=?,updated_at=? WHERE id=? AND report_digest=''`, digest, manifestJSON, time.Now().UnixMilli(), taskID); err != nil {
		return err
	}
	return tx.Commit()
}

func reportManifestDigest(manifest string) string {
	digest := sha256.Sum256([]byte(manifest))
	return hex.EncodeToString(digest[:])
}
