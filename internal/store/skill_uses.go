package store

import (
	"context"
)

// TaskSkillUses maps each skill the Worker of a Task invoked to its count.
func (db *DB) TaskSkillUses(ctx context.Context, taskID int64) (map[string]int, error) {
	rows, err := db.QueryContext(ctx, `SELECT json_extract(data_json,'$.skill'), count(*) FROM events WHERE task_id=? AND kind='skill' AND json_extract(data_json,'$.skill') IS NOT NULL GROUP BY 1`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	uses := map[string]int{}
	for rows.Next() {
		var skill string
		var count int
		if err := rows.Scan(&skill, &count); err != nil {
			return nil, err
		}
		uses[skill] = count
	}
	return uses, rows.Err()
}
