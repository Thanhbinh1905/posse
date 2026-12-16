package store

import "context"

// TaskHistory summarizes one Task's recorded transitions.
type TaskHistory struct {
	// FirstDoneAt is the first transition into done in Unix milliseconds, or 0.
	FirstDoneAt int64
	// Landed is true when a transition recorded a Merge or an accepted Report.
	Landed bool
}

// TaskHistories reads the first done and the landing of each Task created at
// or after sinceMillis.
func (db *DB) TaskHistories(ctx context.Context, projectID, sinceMillis int64) (map[int64]TaskHistory, error) {
	rows, err := db.QueryContext(ctx, `SELECT t.id,
  COALESCE((SELECT MIN(at) FROM signals WHERE task_id=t.id AND verb='done'),0),
  t.landed_ref<>'' OR t.close_reason IN ('merged','reported')
FROM tasks t WHERE t.project_id=? AND t.created_at>=?`, projectID, sinceMillis)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	histories := map[int64]TaskHistory{}
	for rows.Next() {
		var id int64
		var history TaskHistory
		var landed int
		if err := rows.Scan(&id, &history.FirstDoneAt, &landed); err != nil {
			return nil, err
		}
		history.Landed = landed == 1
		histories[id] = history
	}
	return histories, rows.Err()
}
