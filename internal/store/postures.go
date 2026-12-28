package store

import (
	"context"
	"database/sql"
)

// turnRunningSQL lists the Task event kinds that show a turn is running. A
// resumed Pi turn can have no turn_start event (#1907, cause unknown).
const turnRunningSQL = `('turn_start','tool_call','skill')`

// PostureRow holds the stored facts of one active Task that postures read.
// Events and the declaration count from the Task's latest launch or relaunch.
// Turn reads every kind in turnRunningSQL as turn_start.
type PostureRow struct {
	Task
	TurnID, TurnAt            int64
	Turn, TurnData            string
	LastID, LastAt            int64
	Last                      string
	LastData                  string
	ApprovalID                int64
	LimitID                   int64
	LimitSource, LimitData    string
	ProviderError             string
	Exited, Pending, Decision bool
}

func (db *DB) PostureRows(ctx context.Context, projectID int64) ([]PostureRow, error) {
	rows, err := db.QueryContext(ctx, `WITH active AS (
 SELECT t.id, t.seq, t.title, t.pane_id, t.harness, t.state, t.launches, t.worktree_path, t.last_worktree_hash, t.last_progress_at,
 COALESCE((SELECT MAX(a.created_at) FROM actions a WHERE a.task_id=t.id AND a.kind IN ('launch','relaunch')), 0) AS launched_at
 FROM tasks t WHERE t.project_id=? AND t.state='active' AND t.launches>0)
SELECT t.id, t.seq, t.title, t.pane_id, t.harness, t.state, t.launches, t.worktree_path, t.last_worktree_hash, t.last_progress_at,
 COALESCE((SELECT s.kind FROM events s WHERE s.id=(SELECT MAX(id) FROM events WHERE task_id=t.id AND kind IN ('done','ask','fail','paused'))
  AND s.received_at>t.launched_at AND s.received_at>=COALESCE((SELECT MAX(delivered_at) FROM messages WHERE task_id=t.id),0)),''),
 COALESCE(b.id,0), COALESCE(CASE WHEN b.kind IN `+turnRunningSQL+` THEN 'turn_start' ELSE b.kind END,''), COALESCE(b.received_at,0), COALESCE(b.data_json,''),
 COALESCE(l.id,0), COALESCE(l.kind,''), COALESCE(l.received_at,0), COALESCE(l.data_json,''),
 CASE WHEN l.kind='approval_wait' THEN (SELECT MIN(e.id) FROM events e WHERE e.task_id=t.id AND e.kind='approval_wait'
  AND e.id>(SELECT COALESCE(MAX(o.id),0) FROM events o WHERE o.task_id=t.id AND o.kind<>'approval_wait')) ELSE 0 END,
 COALESCE(u.id,0), COALESCE(u.source,''), COALESCE(u.data_json,''), COALESCE(json_extract(pe.data_json,'$.error'),''),
 EXISTS(SELECT 1 FROM events e WHERE e.task_id=t.id AND e.kind IN ('exit','pane_exit') AND e.action_id IS NULL AND e.received_at>=t.launched_at),
 EXISTS(SELECT 1 FROM actions a WHERE a.task_id=t.id AND a.state='pending'),
 EXISTS(SELECT 1 FROM decisions d WHERE d.task_id=t.id AND d.answered_at=0 AND d.obsolete_at=0)
FROM active t
LEFT JOIN events b ON b.id=(SELECT e.id FROM events e WHERE e.task_id=t.id AND (e.kind='turn_end' OR e.kind IN `+turnRunningSQL+`) AND e.received_at>=t.launched_at ORDER BY e.id DESC LIMIT 1)
LEFT JOIN events l ON l.id=(SELECT e.id FROM events e WHERE e.task_id=t.id AND e.kind<>'provider_error' AND e.received_at>=t.launched_at ORDER BY e.id DESC LIMIT 1)
LEFT JOIN events pe ON pe.id=(SELECT e.id FROM events e WHERE e.task_id=t.id AND e.kind='provider_error' AND e.received_at>=t.launched_at AND (e.source='claude' AND e.id>b.id OR e.source='pi' AND b.kind='turn_end' AND e.id<b.id AND e.id>COALESCE((SELECT MAX(s.id) FROM events s WHERE s.task_id=t.id AND s.id<b.id AND (s.kind='turn_end' OR s.kind IN `+turnRunningSQL+`)),0)) ORDER BY e.id DESC LIMIT 1)
LEFT JOIN events u ON u.id=(SELECT e.id FROM events e WHERE e.task_id=t.id AND e.kind='usage_limit' AND e.received_at>=t.launched_at
 AND e.id>(SELECT COALESCE(MAX(s.id),0) FROM events s WHERE s.task_id=t.id AND s.kind IN `+turnRunningSQL+`) ORDER BY e.id DESC LIMIT 1)`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []PostureRow
	for rows.Next() {
		row := PostureRow{Task: Task{ProjectID: projectID}}
		var state string
		if err := rows.Scan(&row.ID, &row.Seq, &row.Title, &row.PaneID, &row.Harness, &state, &row.Launches, &row.WorktreePath, &row.LastWorktreeHash, &row.LastProgressAt, &row.Declared,
			&row.TurnID, &row.Turn, &row.TurnAt, &row.TurnData, &row.LastID, &row.Last, &row.LastAt, &row.LastData, &row.ApprovalID,
			&row.LimitID, &row.LimitSource, &row.LimitData, &row.ProviderError, &row.Exited, &row.Pending, &row.Decision); err != nil {
			return nil, err
		}
		row.State = State(state)
		result = append(result, row)
	}
	return result, rows.Err()
}

func (db *DB) HasMessageDeliveryNoticeSince(ctx context.Context, projectID, taskID, messageCreatedAt int64) (bool, error) {
	var found bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM inbox WHERE project_id=? AND task_id=? AND kind='task_stuck' AND json_valid(data_json) AND json_extract(data_json,'$.posture')='message_delivery' AND created_at>=?)`, projectID, taskID, messageCreatedAt).Scan(&found)
	return found, err
}

// RaiseNotice inserts notice unless the Task already has one of its kind
// with the same once key. It reports whether it inserted.
func (db *DB) RaiseNotice(ctx context.Context, notice Notice, onceKey string) (bool, error) {
	result, err := db.ExecContext(ctx, `INSERT INTO inbox(project_id,task_id,kind,summary,data_json,created_at)
 SELECT ?,?,?,?,json_set(?,'$.once_key',?),? WHERE NOT EXISTS(SELECT 1 FROM inbox
 WHERE project_id=? AND task_id IS ? AND kind=? AND json_valid(data_json) AND json_extract(data_json,'$.once_key')=?)`,
		notice.ProjectID, sql.NullInt64{Int64: notice.TaskID, Valid: notice.TaskID != 0}, notice.Kind, notice.Summary, notice.DataJSON, onceKey, notice.CreatedAt,
		notice.ProjectID, sql.NullInt64{Int64: notice.TaskID, Valid: notice.TaskID != 0}, notice.Kind, onceKey)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	if err != nil || count == 0 {
		return false, err
	}
	return true, nil
}
