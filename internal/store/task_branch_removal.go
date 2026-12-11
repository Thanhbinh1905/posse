package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

var ErrTaskBranchRemovalTipChanged = errors.New("Task branch changed since safe removal was authorized")

func (db *DB) AuthorizeTaskBranchRemoval(ctx context.Context, projectID, taskID, intentID int64, ref, tip string) error {
	if projectID < 1 || taskID < 1 || intentID < 1 || !strings.HasPrefix(ref, "refs/heads/") || tip == "" {
		return fmt.Errorf("project, Task, teardown intent, branch ref and tip are required")
	}
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var intentProjectID, intentTaskID int64
	var command, step string
	if err := tx.QueryRowContext(ctx, `SELECT project_id,task_id,command,step FROM intents WHERE id=?`, intentID).Scan(&intentProjectID, &intentTaskID, &command, &step); err != nil {
		return err
	}
	if intentProjectID != projectID || intentTaskID != taskID || command != "teardown" || step != "in_progress:branch.remove" {
		return fmt.Errorf("branch removal requires its active Teardown branch.remove step")
	}
	var recordedTip string
	err = tx.QueryRowContext(ctx, `SELECT tip FROM task_branch_removal_authorizations WHERE project_id=? AND task_id=? AND ref=?`, projectID, taskID, ref).Scan(&recordedTip)
	if err == nil {
		if recordedTip != tip {
			return ErrTaskBranchRemovalTipChanged
		}
		return tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO task_branch_removal_authorizations(project_id,task_id,intent_id,ref,tip,authorized_at) VALUES(?,?,?,?,?,?)`, projectID, taskID, intentID, ref, tip, time.Now().UnixMilli()); err != nil {
		return err
	}
	return tx.Commit()
}

func (db *DB) TaskBranchRemovalAuthorization(ctx context.Context, projectID, taskID int64, ref string) (string, bool, error) {
	var tip string
	err := db.QueryRowContext(ctx, `SELECT tip FROM task_branch_removal_authorizations WHERE project_id=? AND task_id=? AND ref=?`, projectID, taskID, ref).Scan(&tip)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return tip, true, nil
}
