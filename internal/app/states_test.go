package app

import (
	"context"
	"github.com/thanhbinh1905/posse/internal/store"
	"testing"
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
		_, err := db.ExecContext(ctx, `UPDATE tasks SET state='closed',close_reason=CASE WHEN EXISTS(SELECT 1 FROM task_members r WHERE r.task_id=tasks.id AND r.state='merged') AND NOT EXISTS(SELECT 1 FROM task_members r WHERE r.task_id=tasks.id AND r.state NOT IN ('merged','unchanged')) THEN 'merged' WHEN type<>'change' THEN 'reported' ELSE 'discarded' END WHERE id=?`, taskID)
		return err
	case old == "merged":
		if _, err := db.ExecContext(ctx, `UPDATE task_members SET state='merged',landed_ref=CASE WHEN landed_ref='' THEN 'merged' ELSE landed_ref END WHERE task_id=?`, taskID); err != nil {
			return err
		}
		_, err := db.ExecContext(ctx, `UPDATE tasks SET state='active' WHERE id=?`, taskID)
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

func seedDeclaration(t *testing.T, db *store.DB, taskID int64, kind, note string, data map[string]any) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), `INSERT INTO events(task_id,kind,data_json,received_at)
 VALUES(?,?,json_set(COALESCE(NULLIF(?,'null'),'{}'),'$.note',?),?)`, taskID, kind, marshalJSON(data), note, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
}
