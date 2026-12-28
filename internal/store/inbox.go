package store

import (
	"context"
	"database/sql"
	"sort"
	"time"
)

// A running relaunch holds back the Task's exit Notice: it settles the Notice
// if the Worker comes back.
const deliverableInboxSQL = ` AND NOT (kind='task_exited' AND EXISTS(SELECT 1 FROM actions a WHERE a.task_id=inbox.task_id AND a.kind='relaunch' AND a.state='pending'))`

// ClaimInbox claims every unclaimed open Notice of the Project in one
// statement, so two concurrent claimers never return the same row. A seen
// claim is one whose output enters the Lead's conversation directly.
func (db *DB) ClaimInbox(ctx context.Context, projectID int64, session string, seen bool) ([]Notice, error) {
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var lastClaimedAt int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(claimed_at), 0) FROM inbox WHERE project_id=?`, projectID).Scan(&lastClaimedAt); err != nil {
		return nil, err
	}
	now := max(time.Now().UnixMilli(), lastClaimedAt+1)
	var seenAt sql.NullInt64
	if seen {
		seenAt = sql.NullInt64{Int64: now, Valid: true}
	}
	rows, err := tx.QueryContext(ctx, `UPDATE inbox SET claimed_at=?, claim_session=?, acked_at=?
		WHERE project_id=? AND claimed_at=0 AND acked_at IS NULL`+deliverableInboxSQL+`
		RETURNING id, project_id, COALESCE(task_id, 0), kind, summary, data_json, created_at`, now, session, seenAt, projectID)
	if err != nil {
		return nil, err
	}
	var notices []Notice
	for rows.Next() {
		var notice Notice
		if err := rows.Scan(&notice.ID, &notice.ProjectID, &notice.TaskID, &notice.Kind, &notice.Summary, &notice.DataJSON, &notice.CreatedAt); err != nil {
			_ = rows.Close()
			return nil, err
		}
		notices = append(notices, notice)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if len(notices) == 0 {
		return nil, nil
	}
	sort.Slice(notices, func(i, j int) bool { return notices[i].ID < notices[j].ID })
	return notices, nil
}

// LastReadInbox returns the newest fully read claim batch for a Project.
func (db *DB) LastReadInbox(ctx context.Context, projectID int64) ([]Notice, int64, error) {
	var claimedAt int64
	err := db.QueryRowContext(ctx, `SELECT COALESCE(MAX(claimed_at), 0) FROM inbox
		WHERE project_id=? AND claimed_at>0 GROUP BY claimed_at
		HAVING COUNT(*)=COUNT(acked_at) ORDER BY claimed_at DESC LIMIT 1`, projectID).Scan(&claimedAt)
	if IsNotFound(err) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	if claimedAt == 0 {
		return nil, 0, nil
	}
	rows, err := db.QueryContext(ctx, `SELECT id, project_id, COALESCE(task_id, 0), kind, summary, data_json, created_at, acked_at
		FROM inbox WHERE project_id=? AND claimed_at=? ORDER BY id`, projectID, claimedAt)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var notices []Notice
	var readAt int64
	for rows.Next() {
		var notice Notice
		if err := rows.Scan(&notice.ID, &notice.ProjectID, &notice.TaskID, &notice.Kind, &notice.Summary, &notice.DataJSON, &notice.CreatedAt, &notice.AckedAt); err != nil {
			return nil, 0, err
		}
		if notice.AckedAt > readAt {
			readAt = notice.AckedAt
		}
		notices = append(notices, notice)
	}
	return notices, readAt, rows.Err()
}

// UnclaimedInbox returns the number of unclaimed open Notices of the
// Project, the newest one's id and when the oldest one was raised.
func (db *DB) UnclaimedInbox(ctx context.Context, projectID int64) (count, newestID, oldestAt int64, err error) {
	err = db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(MAX(id), 0), COALESCE(MIN(created_at), 0) FROM inbox
		WHERE project_id=? AND claimed_at=0 AND acked_at IS NULL`+deliverableInboxSQL, projectID).Scan(&count, &newestID, &oldestAt)
	return count, newestID, oldestAt, err
}

// ReleaseInbox returns the Project's claimed rows that no Lead turn has seen
// to unclaimed, except those of claim session keep. With keep "" it also
// keeps Codex thread claims: `codex queue` stores the batch in the thread, so
// a Lead that resumes the thread still reads it.
func (db *DB) ReleaseInbox(ctx context.Context, projectID int64, keep string) error {
	return releaseInbox(ctx, db, projectID, keep)
}

func releaseInbox(ctx context.Context, db noticeExecer, projectID int64, keep string) error {
	_, err := db.ExecContext(ctx, `UPDATE inbox SET claimed_at=0, claim_session=''
		WHERE project_id=? AND acked_at IS NULL AND claimed_at>0 AND claim_session<>?
			AND (?<>'' OR claim_session NOT LIKE 'codex:%')`, projectID, keep, keep)
	return err
}

// markInboxSeen applies a Lead turn_end: a claimed row is seen once a Lead
// turn that started after its claim ends. That is this turn when the Lead was
// idle at the claim, a turn_start was recorded after it, or a tool ran after
// an earlier turn_end that followed it (#1919). Hook processes can record a
// turn's turn_end after a claim made at that turn's end, so a turn that was
// running at the claim does not count.
func markInboxSeen(ctx context.Context, db noticeExecer, projectID, eventID, at int64) error {
	_, err := db.ExecContext(ctx, `UPDATE inbox SET acked_at=?
		WHERE project_id=? AND acked_at IS NULL AND claimed_at>0 AND claimed_at<? AND (
			COALESCE((SELECT kind FROM events e WHERE e.project_id=inbox.project_id AND e.task_id IS NULL
				AND (e.kind='turn_end' OR e.kind IN `+turnRunningSQL+`) AND e.received_at<=inbox.claimed_at ORDER BY e.id DESC LIMIT 1), 'turn_end')='turn_end'
			OR EXISTS (SELECT 1 FROM events e WHERE e.project_id=inbox.project_id AND e.task_id IS NULL
				AND e.received_at>inbox.claimed_at AND e.id<? AND (e.kind='turn_start' OR e.kind IN `+turnRunningSQL+` AND EXISTS (
					SELECT 1 FROM events p WHERE p.project_id=e.project_id AND p.task_id IS NULL AND p.kind='turn_end' AND p.received_at>inbox.claimed_at AND p.id<e.id))))`, at, projectID, at, eventID)
	return err
}

// LeadIdle treats a session boundary as ending any preceding turn.
func (db *DB) LeadIdle(ctx context.Context, projectID int64) (bool, error) {
	var running bool
	err := db.QueryRowContext(ctx, `SELECT kind IN `+turnRunningSQL+` FROM events WHERE project_id=? AND task_id IS NULL
		AND (kind IN ('turn_end','session_start','exit','pane_exit') OR kind='provider_error' AND source='claude' OR kind IN `+turnRunningSQL+`) ORDER BY id DESC LIMIT 1`, projectID).Scan(&running)
	if IsNotFound(err) {
		return true, nil
	}
	return !running, err
}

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
