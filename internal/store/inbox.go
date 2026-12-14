package store

import (
	"context"
	"database/sql"
	"sort"
	"time"
)

// InboxDaemonSession is the claim session of rows the daemon claims for a
// Codex Lead; a daemon start releases them because their wake may be lost.
const InboxDaemonSession = "daemon"

// ClaimInbox claims every unclaimed open Notice of the Project in one
// statement, so two concurrent claimers never return the same row. A seen
// claim is one whose output enters the Lead's conversation directly.
func (db *DB) ClaimInbox(ctx context.Context, projectID int64, session string, seen bool) ([]Notice, error) {
	now := time.Now().UnixMilli()
	var seenAt sql.NullInt64
	if seen {
		seenAt = sql.NullInt64{Int64: now, Valid: true}
	}
	rows, err := db.QueryContext(ctx, `UPDATE notices SET claimed_at=?, claim_session=?, acked_at=?
		WHERE project_id=? AND claimed_at=0 AND acked_at IS NULL
		RETURNING id, project_id, COALESCE(task_id, 0), kind, summary, data_json, created_at`, now, session, seenAt, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var notices []Notice
	for rows.Next() {
		var notice Notice
		if err := rows.Scan(&notice.ID, &notice.ProjectID, &notice.TaskID, &notice.Kind, &notice.Summary, &notice.DataJSON, &notice.CreatedAt); err != nil {
			return nil, err
		}
		notices = append(notices, notice)
	}
	if err := rows.Err(); err != nil || len(notices) == 0 {
		return nil, err
	}
	sort.Slice(notices, func(i, j int) bool { return notices[i].ID < notices[j].ID })
	return notices, db.PersistProject(ctx, projectID)
}

// UnclaimedInbox returns the number of unclaimed open Notices of the
// Project, the newest one's id and when the oldest one was raised.
func (db *DB) UnclaimedInbox(ctx context.Context, projectID int64) (count, newestID, oldestAt int64, err error) {
	err = db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(MAX(id), 0), COALESCE(MIN(created_at), 0) FROM notices
		WHERE project_id=? AND claimed_at=0 AND acked_at IS NULL`, projectID).Scan(&count, &newestID, &oldestAt)
	return count, newestID, oldestAt, err
}

// ReleaseInbox returns claimed rows that no Lead turn has seen to unclaimed.
// projectID 0 means every Project; session "" means every claim session.
func (db *DB) ReleaseInbox(ctx context.Context, projectID int64, session string) error {
	_, err := db.ExecContext(ctx, `UPDATE notices SET claimed_at=0, claim_session=''
		WHERE acked_at IS NULL AND claimed_at>0 AND (?=0 OR project_id=?) AND (?='' OR claim_session=?)`, projectID, projectID, session, session)
	return err
}

// markInboxSeen applies a Lead turn_end: a claimed row is seen once a Lead
// turn that started after its claim ends. That is this turn when the Lead was
// idle at the claim, and otherwise any turn after the one running then.
func markInboxSeen(ctx context.Context, db *DB, projectID, eventID, at int64) error {
	_, err := db.ExecContext(ctx, `UPDATE notices SET acked_at=?
		WHERE project_id=? AND acked_at IS NULL AND claimed_at>0 AND claimed_at<? AND (
			COALESCE((SELECT kind FROM events e WHERE e.project_id=notices.project_id AND e.task_id IS NULL
				AND e.kind IN ('turn_start','turn_end') AND e.received_at<=notices.claimed_at ORDER BY e.id DESC LIMIT 1), 'turn_end')='turn_end'
			OR EXISTS (SELECT 1 FROM events e WHERE e.project_id=notices.project_id AND e.task_id IS NULL
				AND e.kind='turn_end' AND e.received_at>notices.claimed_at AND e.id<?))`, at, projectID, at, eventID)
	return err
}

// LeadIdle reports whether the Lead's last turn boundary is a turn end. A
// Lead without recorded boundaries counts as idle.
func (db *DB) LeadIdle(ctx context.Context, projectID int64) (bool, error) {
	var kind string
	err := db.QueryRowContext(ctx, `SELECT kind FROM events WHERE project_id=? AND task_id IS NULL
		AND kind IN ('turn_start','turn_end') ORDER BY id DESC LIMIT 1`, projectID).Scan(&kind)
	if IsNotFound(err) {
		return true, nil
	}
	return kind == "turn_end", err
}

// LeadSession returns the session id the Lead's latest hook event of source
// carried, or "".
func (db *DB) LeadSession(ctx context.Context, projectID int64, source string) (string, error) {
	var session sql.NullString
	err := db.QueryRowContext(ctx, `SELECT json_extract(data_json,'$.session_id') FROM events
		WHERE project_id=? AND task_id IS NULL AND source=? AND json_extract(data_json,'$.session_id') IS NOT NULL
		ORDER BY id DESC LIMIT 1`, projectID, source).Scan(&session)
	if IsNotFound(err) {
		return "", nil
	}
	return session.String, err
}

// SeenReportedTasks returns the Project's reported Tasks whose task_done
// Notice a Lead turn has seen.
func (db *DB) SeenReportedTasks(ctx context.Context, projectID int64) ([]Task, error) {
	rows, err := db.QueryContext(ctx, `SELECT t.id, t.project_id, t.seq, t.title, t.state, t.merge_mode, t.pr_url FROM tasks t
		WHERE t.project_id=? AND t.state='reported' AND EXISTS (SELECT 1 FROM notices n
			WHERE n.task_id=t.id AND n.kind='task_done' AND n.acked_at IS NOT NULL)`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var tasks []Task
	for rows.Next() {
		var task Task
		if err := rows.Scan(&task.ID, &task.ProjectID, &task.Seq, &task.Title, &task.State, &task.MergeMode, &task.PRURL); err != nil {
			return nil, err
		}
		tasks = append(tasks, task)
	}
	return tasks, rows.Err()
}
