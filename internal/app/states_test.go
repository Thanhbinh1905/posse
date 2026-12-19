package app

import (
	"context"
	"github.com/thanhbinh1905/posse/internal/store"
	"time"
)

const (
	stateSpawning      store.State = "spawning"
	stateWorking       store.State = "working"
	stateNeedsDecision store.State = "needs-decision"
	stateBlocked       store.State = "blocked"
	stateStalled       store.State = "stalled"
	stateDone          store.State = "done"
	stateMerging       store.State = "merging"
	stateMerged        store.State = "merged"
	stateReported      store.State = "reported"
	stateFailed        store.State = "failed"
	stateLost          store.State = "lost"
	stateTornDown      store.State = "torn-down"
)

// declareForTest sets a Task to the stored state and declaration a pre-W4a
// state name maps to: done, merging and reported declare done, needs-decision
// asks, failed fails, merged lands, torn-down closes, and the rest reopen;
// all but spawning record a turn start.
func declareForTest(ctx context.Context, db *store.DB, taskID int64, old string) error {
	verb := map[string]string{"done": "done", "merging": "done", "reported": "done", "needs-decision": "ask", "failed": "fail"}[old]
	switch {
	case old == "torn-down" || old == "closed":
		_, err := db.ExecContext(ctx, `UPDATE tasks SET state='closed', close_reason=CASE WHEN landed_ref<>'' THEN 'merged' WHEN type<>'change' THEN 'reported' ELSE 'discarded' END WHERE id=?`, taskID)
		return err
	case old == "merged":
		_, err := db.ExecContext(ctx, `UPDATE tasks SET state='active', landed_ref=CASE WHEN landed_ref='' THEN 'merged' ELSE landed_ref END WHERE id=?`, taskID)
		return err
	case verb != "":
		if _, err := db.ExecContext(ctx, `UPDATE tasks SET state='active' WHERE id=?`, taskID); err != nil {
			return err
		}
		_, err := db.ExecContext(ctx, `INSERT INTO signals(task_id,verb,note,data_json,at) SELECT ?,?,COALESCE((SELECT note FROM signals WHERE task_id=? AND verb=? ORDER BY id DESC LIMIT 1),''),COALESCE((SELECT data_json FROM signals WHERE task_id=? AND verb=? ORDER BY id DESC LIMIT 1),'{}'),MAX(?,COALESCE((SELECT MAX(created_at) FROM actions WHERE task_id=?),0),COALESCE((SELECT MAX(delivered_at) FROM messages WHERE task_id=?),0))+1`, taskID, verb, taskID, verb, taskID, verb, time.Now().UnixMilli(), taskID, taskID)
		return err
	}
	if _, err := db.ExecContext(ctx, `UPDATE tasks SET state='active' WHERE id=?`, taskID); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `UPDATE signals SET at=0 WHERE task_id=? AND verb IN ('done','ask','fail')`, taskID); err != nil || old == "spawning" {
		return err
	}
	_, err := db.ExecContext(ctx, `INSERT INTO events(received_at,source,name,kind,project_id,task_id,pane_id,data_json) SELECT 0,'test','test','turn_start',project_id,id,'','{}' FROM tasks WHERE id=?`, taskID)
	return err
}

// legacyState names a Task by the pre-W4a state it derives to.
func legacyState(task store.Task) store.State {
	switch {
	case task.State != store.StateActive:
		if task.State == store.StateClosed {
			return stateTornDown
		}
		return task.State
	case task.Merged():
		return stateMerged
	case task.Declared == "done" && task.Type != "change":
		return stateReported
	case task.Declared == "done" && (task.GatedSHA != "" || task.Merging):
		return stateMerging
	case task.Declared == "done":
		return stateDone
	case task.Declared == "ask":
		return stateNeedsDecision
	case task.Declared == "fail":
		return stateFailed
	case task.PaneID == "":
		return stateSpawning
	}
	return stateWorking
}
