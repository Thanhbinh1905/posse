package store

import (
	"context"
	"database/sql"
	"errors"
)

type GreenhouseReviewRetryEpoch struct {
	ID                 int64
	TaskID             int64
	Repository         string
	RequestedHead      string
	RetriedAt          int64
	FailureCountBefore int
}

type GreenhouseReviewRequest struct {
	ID                   int64
	ProjectID            int64
	TaskID               int64
	Repository           string
	RequestedHead        string
	Provider             string
	RequestedAt          int64
	SettledAt            int64
	Outcome              string
	VerdictID            *int64
	Grant                string
	FailureCount         int
	RetryEpoch           int64
	RetryFailureBaseline int
}

func (db *DB) RecordGreenhouseReviewRequest(ctx context.Context, request GreenhouseReviewRequest) error {
	if request.Provider != GreenhouseReviewProvider || request.TaskID < 1 || request.ProjectID < 1 || request.Repository == "" || len(request.RequestedHead) != 40 && len(request.RequestedHead) != 64 || request.RequestedAt < 1 || request.SettledAt < request.RequestedAt {
		return errors.New("invalid Greenhouse review request")
	}
	if request.Outcome != "verdict" && request.Outcome != "refused" && request.Outcome != "failed" && request.Outcome != "head_mismatch" {
		return errors.New("invalid Greenhouse review request outcome")
	}
	var belongs bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tasks WHERE id=? AND project_id=?)`, request.TaskID, request.ProjectID).Scan(&belongs); err != nil {
		return err
	}
	if !belongs {
		return errors.New("greenhouse request Task does not belong to its Project")
	}
	failureIncrement := 0
	if request.Outcome == "failed" {
		failureIncrement = 1
	}
	var verdictID any
	if request.Grant != "" {
		var id int64
		err := db.QueryRowContext(ctx, `SELECT id FROM verdicts WHERE grant_id=? AND task_id=? AND repo=? AND provider='greenhouse' AND mode IN ('parallel','gate')`, request.Grant, request.TaskID, request.Repository).Scan(&id)
		if err == nil {
			verdictID = id
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	if request.Outcome == "verdict" && verdictID == nil {
		return errors.New("greenhouse verdict request has no linked Verdict")
	}
	if request.Grant != "" {
		var existing GreenhouseReviewRequest
		err := db.QueryRowContext(ctx, `SELECT id,project_id,task_id,repo,requested_head,provider,requested_at,settled_at,outcome,COALESCE(grant_id,'') FROM greenhouse_review_requests WHERE task_id=? AND repo=? AND grant_id=?`, request.TaskID, request.Repository, request.Grant).Scan(
			&existing.ID, &existing.ProjectID, &existing.TaskID, &existing.Repository, &existing.RequestedHead, &existing.Provider, &existing.RequestedAt, &existing.SettledAt, &existing.Outcome, &existing.Grant)
		if err == nil {
			if existing.ProjectID != request.ProjectID || existing.RequestedHead != request.RequestedHead || (existing.RequestedAt != request.RequestedAt && existing.Outcome != "failed" && existing.Outcome != "refused") {
				return errors.New("greenhouse review grant changed request identity")
			}
			if existing.Outcome != "failed" && existing.Outcome != "refused" {
				return nil
			}
			_, err = db.ExecContext(ctx, `UPDATE greenhouse_review_requests SET settled_at=?,outcome=?,verdict_id=?,failure_count=failure_count+? WHERE id=?`, request.SettledAt, request.Outcome, verdictID, failureIncrement, existing.ID)
			if err != nil {
				return err
			}
			return db.PersistTask(ctx, request.TaskID)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	_, err := db.ExecContext(ctx, `INSERT INTO greenhouse_review_requests(project_id,task_id,repo,requested_head,provider,requested_at,settled_at,outcome,verdict_id,grant_id,failure_count) VALUES(?,?,?,?,?,?,?,?,?,NULLIF(?,''),?)`,
		request.ProjectID, request.TaskID, request.Repository, request.RequestedHead, request.Provider, request.RequestedAt, request.SettledAt, request.Outcome, verdictID, request.Grant, failureIncrement)
	if err != nil {
		return err
	}
	return db.PersistTask(ctx, request.TaskID)
}

func (db *DB) HasCurrentGreenhouseReviewRequest(ctx context.Context, taskID int64, repository, head string) (bool, error) {
	var exists bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM greenhouse_review_requests r JOIN current_verdicts v ON v.id=r.verdict_id
		WHERE r.task_id=? AND r.repo=? AND r.requested_head=? AND r.outcome='verdict')`, taskID, repository, head).Scan(&exists)
	return exists, err
}

func (db *DB) RecordGreenhouseReviewRetry(ctx context.Context, taskID int64, repository, head string, retriedAt int64) error {
	if taskID < 1 || repository == "" || len(head) != 40 && len(head) != 64 || retriedAt < 1 {
		return errors.New("invalid Greenhouse review retry epoch")
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO greenhouse_review_retry_epochs(task_id,repo,requested_head,retried_at,failure_count_before)
VALUES(?,?,?, ?, COALESCE((SELECT SUM(CASE WHEN failure_count=0 AND outcome='failed' THEN 1 ELSE failure_count END) FROM greenhouse_review_requests WHERE task_id=? AND repo=? AND requested_head=?),0))`, taskID, repository, head, retriedAt, taskID, repository, head); err != nil {
		return err
	}
	return db.PersistTask(ctx, taskID)
}

func (db *DB) GreenhouseReviewRetryEpochs(ctx context.Context, taskID int64) ([]GreenhouseReviewRetryEpoch, error) {
	rows, err := db.QueryContext(ctx, `SELECT id,task_id,repo,requested_head,retried_at,failure_count_before FROM greenhouse_review_retry_epochs WHERE task_id=? ORDER BY id`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var epochs []GreenhouseReviewRetryEpoch
	for rows.Next() {
		var epoch GreenhouseReviewRetryEpoch
		if err := rows.Scan(&epoch.ID, &epoch.TaskID, &epoch.Repository, &epoch.RequestedHead, &epoch.RetriedAt, &epoch.FailureCountBefore); err != nil {
			return nil, err
		}
		epochs = append(epochs, epoch)
	}
	return epochs, rows.Err()
}

func (db *DB) GreenhouseReviewRequests(ctx context.Context, projectID int64) ([]GreenhouseReviewRequest, error) {
	rows, err := db.QueryContext(ctx, `SELECT r.id,r.project_id,r.task_id,r.repo,r.requested_head,r.provider,r.requested_at,r.settled_at,r.outcome,r.verdict_id,COALESCE(r.grant_id,''),r.failure_count,
COALESCE((SELECT e.retried_at FROM greenhouse_review_retry_epochs e WHERE e.task_id=r.task_id AND e.repo=r.repo AND e.requested_head=r.requested_head ORDER BY e.id DESC LIMIT 1),0),
COALESCE((SELECT e.failure_count_before FROM greenhouse_review_retry_epochs e WHERE e.task_id=r.task_id AND e.repo=r.repo AND e.requested_head=r.requested_head ORDER BY e.id DESC LIMIT 1),0)
FROM greenhouse_review_requests r WHERE r.project_id=? ORDER BY r.requested_at,r.id`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var requests []GreenhouseReviewRequest
	for rows.Next() {
		var request GreenhouseReviewRequest
		if err := rows.Scan(&request.ID, &request.ProjectID, &request.TaskID, &request.Repository, &request.RequestedHead, &request.Provider, &request.RequestedAt, &request.SettledAt, &request.Outcome, &request.VerdictID, &request.Grant, &request.FailureCount, &request.RetryEpoch, &request.RetryFailureBaseline); err != nil {
			return nil, err
		}
		requests = append(requests, request)
	}
	return requests, rows.Err()
}
