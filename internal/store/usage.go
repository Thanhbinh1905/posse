package store

import (
	"context"
	"encoding/json"
	"time"
)

// LastUsage is when the totals of a Task, or of the Lead for task 0, were last
// recorded, or 0.
func (db *DB) LastUsage(ctx context.Context, projectID, taskID int64) (at int64, err error) {
	err = db.QueryRowContext(ctx, `SELECT COALESCE(MAX(received_at),0) FROM events WHERE project_id=? AND task_id IS ? AND kind='usage'`, projectID, nullableID(taskID)).Scan(&at)
	return at, err
}

func (db *DB) RecordUsage(ctx context.Context, at time.Time, projectID, taskID int64, rows map[string][]any) error {
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for kind, values := range rows {
		for _, value := range values {
			data, err := json.Marshal(value)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO events(received_at,applied_at,source,kind,project_id,task_id,data_json) VALUES(?1,?1,'posse',?2,?3,?4,?5)`, at.UnixMilli(), kind, projectID, nullableID(taskID), string(data)); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func (db *DB) TaskUsage(ctx context.Context, taskID int64) (map[string][]json.RawMessage, error) {
	var data []byte
	err := db.QueryRowContext(ctx, `SELECT json_group_object(kind,json(rows)) FROM (SELECT kind,json_group_array(json(data_json)) AS rows
 FROM events WHERE task_id=? AND kind IN ('usage','greenhouse_usage','changed_lines') GROUP BY kind)`, taskID).Scan(&data)
	if err != nil {
		return nil, err
	}
	var usage map[string][]json.RawMessage
	err = json.Unmarshal(data, &usage)
	return usage, err
}

// LeadSessions lists every session the Project's Lead is known to have used.
func (db *DB) LeadSessions(ctx context.Context, projectID int64) ([]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT lead_session FROM projects WHERE id=?1 AND lead_session<>''
 UNION SELECT json_extract(data_json,'$.session_id') FROM events WHERE project_id=?1 AND task_id IS NULL
 AND (kind='lead_session' OR source='codex') AND json_extract(data_json,'$.session_id')<>''`, projectID)
	return collect(rows, err, func(session *string) []any { return []any{session} })
}
