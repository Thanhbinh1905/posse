package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

func (db *DB) AcquireSandbox(ctx context.Context, projectID, taskID int64, basePath string) (Sandbox, error) {
	return db.acquireSandbox(ctx, projectID, taskID, basePath, false)
}

func (db *DB) CreateTaskSandbox(ctx context.Context, projectID, taskID int64, path string) (Sandbox, error) {
	return db.acquireSandbox(ctx, projectID, taskID, path, true)
}

func (db *DB) acquireSandbox(ctx context.Context, projectID, taskID int64, basePath string, fresh bool) (Sandbox, error) {
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return Sandbox{}, err
	}
	defer tx.Rollback()
	now := time.Now().UnixMilli()
	var sandbox Sandbox
	if fresh {
		err = tx.QueryRowContext(ctx, `INSERT INTO mounts(project_id,n,path,state,task_id,acquired_at,released_at) SELECT ?,COALESCE(MAX(n),0)+1,?,'held',?,?,0 FROM mounts WHERE project_id=? ON CONFLICT(path) DO UPDATE SET state='held',task_id=excluded.task_id,acquired_at=excluded.acquired_at,released_at=0 WHERE mounts.state='idle' OR mounts.task_id=excluded.task_id RETURNING id,project_id,n,path,state,task_id,acquired_at,released_at`, projectID, basePath, taskID, now, projectID).Scan(&sandbox.ID, &sandbox.ProjectID, &sandbox.Number, &sandbox.Path, &sandbox.State, &sandbox.TaskID, &sandbox.AcquiredAt, &sandbox.ReleasedAt)
	} else {
		err = tx.QueryRowContext(ctx, `UPDATE mounts SET state='held',task_id=?,acquired_at=?,released_at=0 WHERE id=(SELECT id FROM mounts WHERE project_id=? AND state='idle' ORDER BY n LIMIT 1) AND state='idle' RETURNING id,project_id,n,path,state,task_id,acquired_at,released_at`, taskID, now, projectID).Scan(&sandbox.ID, &sandbox.ProjectID, &sandbox.Number, &sandbox.Path, &sandbox.State, &sandbox.TaskID, &sandbox.AcquiredAt, &sandbox.ReleasedAt)
	}
	if !fresh && errors.Is(err, sql.ErrNoRows) {
		err = tx.QueryRowContext(ctx, `INSERT INTO mounts(project_id,n,path,state,task_id,acquired_at,released_at) SELECT ?,COALESCE(MAX(n),0)+1,? || '/sandbox-' || (COALESCE(MAX(n),0)+1),'held',?,?,0 FROM mounts WHERE project_id=? RETURNING id,project_id,n,path,state,task_id,acquired_at,released_at`, projectID, basePath, taskID, now, projectID).Scan(&sandbox.ID, &sandbox.ProjectID, &sandbox.Number, &sandbox.Path, &sandbox.State, &sandbox.TaskID, &sandbox.AcquiredAt, &sandbox.ReleasedAt)
	}
	if err != nil {
		return Sandbox{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE tasks SET mount_id=?,worktree_path=?,updated_at=? WHERE id=?`, sandbox.ID, sandbox.Path, now, taskID); err != nil {
		return Sandbox{}, err
	}
	if err := tx.Commit(); err != nil {
		return Sandbox{}, err
	}
	if err := db.PersistTask(ctx, taskID); err != nil {
		return Sandbox{}, err
	}
	return sandbox, nil
}
