package store

import (
	"context"
	"time"
)

const (
	StateSpawning      State = "spawning"
	StateWorking       State = "working"
	StateNeedsDecision State = "needs-decision"
	StateBlocked       State = "blocked"
	StateStalled       State = "stalled"
	StateDone          State = "done"
	StateMerging       State = "merging"
	StateMerged        State = "merged"
	StateReported      State = "reported"
	StateFailed        State = "failed"
	StateLost          State = "lost"
	StateTornDown      State = "torn-down"
)

// declareForTest sets a Task to the stored state and declaration a pre-W4a
// state name maps to: done, merging and reported declare done, needs-decision
// asks, failed fails, merged lands, torn-down closes, and the rest reopen;
// all but spawning record a turn start.
func declareForTest(ctx context.Context, db *DB, taskID int64, old string) error {
	verb := map[string]string{"done": "done", "merging": "done", "reported": "done", "needs-decision": "ask", "failed": "fail"}[old]
	switch {
	case old == "torn-down" || old == "closed":
		var projectID int64
		if err := db.QueryRowContext(ctx, `SELECT project_id FROM tasks WHERE id=?`, taskID).Scan(&projectID); err != nil {
			return err
		}
		task, err := db.TaskByID(ctx, projectID, taskID)
		if err != nil {
			return err
		}
		reason := ClosedDiscarded
		if task.Type != "change" {
			reason = ClosedReported
		} else if task.Merged() {
			reason = ClosedMerged
		}
		_, err = db.ExecContext(ctx, `UPDATE tasks SET state='closed', close_reason=? WHERE id=?`, reason, taskID)
		return err
	case old == "merged":
		repos, err := db.TaskRepos(ctx, taskID)
		if err != nil {
			return err
		}
		for i := range repos {
			repos[i].State, repos[i].MergedRef = TaskRepoMerged, "merged"
			if err := db.UpdateTaskRepo(ctx, repos[i]); err != nil {
				return err
			}
		}
		_, err = db.ExecContext(ctx, `UPDATE tasks SET state='active' WHERE id=?`, taskID)
		return err
	case verb != "":
		if _, err := db.ExecContext(ctx, `UPDATE tasks SET state='active' WHERE id=?`, taskID); err != nil {
			return err
		}
		_, err := db.ExecContext(ctx, `INSERT INTO events(task_id,kind,data_json,received_at) SELECT ?,?,COALESCE((SELECT data_json FROM events WHERE task_id=? AND kind=? ORDER BY id DESC LIMIT 1),'{}'),MAX(?,COALESCE((SELECT MAX(created_at) FROM actions WHERE task_id=?),0),COALESCE((SELECT MAX(delivered_at) FROM messages WHERE task_id=?),0))+1`, taskID, verb, taskID, verb, time.Now().UnixMilli(), taskID, taskID)
		return err
	}
	if _, err := db.ExecContext(ctx, `UPDATE tasks SET state='active' WHERE id=?`, taskID); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `UPDATE events SET received_at=0 WHERE task_id=? AND kind IN ('done','ask','fail')`, taskID); err != nil || old == "spawning" {
		return err
	}
	_, err := db.ExecContext(ctx, `INSERT INTO events(received_at,source,kind,project_id,task_id,pane_id,data_json) SELECT 0,'test','turn_start',project_id,id,'','{}' FROM tasks WHERE id=?`, taskID)
	return err
}
