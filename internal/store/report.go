package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"
)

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
