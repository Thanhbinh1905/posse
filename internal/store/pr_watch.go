package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// PRObservationEffect is what one observation of a pull request changes.
// WorkerMessage is queued with the first pr_checks_failed Notice of a head
// while the Task is done or merging; a working Worker learns of the failure
// when its done Signal is refused.
type PRObservationEffect struct {
	Notices       []Notice
	MergedRef     string
	WorkerMessage string
}

// RecordPRObservation stores the observation of a Task's pull request in
// place, its once-keyed Notices and its landing in one transaction. A poll
// whose Task changed PR, head, state or current done while the forge request
// was in flight changes nothing.
func (db *DB) RecordPRObservation(ctx context.Context, observation PRObservation, effect PRObservationEffect, expected Task) (bool, error) {
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var current Task
	var done bool
	if err := tx.QueryRowContext(ctx, `SELECT t.state,t.type,
 COALESCE((SELECT r.pr_url FROM task_members r WHERE r.task_id=t.id AND r.repo=(SELECT p.name FROM projects p WHERE p.id=t.project_id AND p.kind='repo')),''),
 COALESCE((SELECT r.gated_sha FROM task_members r WHERE r.task_id=t.id AND r.repo=(SELECT p.name FROM projects p WHERE p.id=t.project_id AND p.kind='repo')),''),
 COALESCE((SELECT r.landed_ref FROM task_members r WHERE r.task_id=t.id AND r.repo=(SELECT p.name FROM projects p WHERE p.id=t.project_id AND p.kind='repo')),''),
 `+currentDoneSQL+` FROM tasks t WHERE t.id=? AND t.project_id=?`, observation.TaskID, observation.ProjectID).Scan(&current.State, &current.Type, &current.PRURL, &current.GatedSHA, &current.MergedRef, &done); err != nil {
		return false, err
	}
	if current.PRURL != observation.PRURL || current.State != expected.State || done != expected.Done() || current.GatedSHA != expected.GatedSHA || current.PRURL != expected.PRURL {
		return false, nil
	}
	repo := ""
	if err := tx.QueryRowContext(ctx, `SELECT name FROM projects WHERE id=? AND kind='repo'`, observation.ProjectID).Scan(&repo); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	changed, err := recordPRObservationTx(ctx, tx, repo, observation, effect.Notices, current.Type, done, effect.WorkerMessage)
	if err != nil {
		return false, err
	}
	landed := false
	if effect.MergedRef != "" && current.State == StateActive && current.MergedRef == "" {
		now := time.Now().UnixMilli()
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET updated_at=? WHERE id=?`, now, observation.TaskID); err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE task_members SET landed_ref=?,state='merged',updated_at=? WHERE task_id=? AND repo=(SELECT p.name FROM projects p JOIN tasks t ON t.project_id=p.id WHERE t.id=? AND p.kind='repo')`, effect.MergedRef, now, observation.TaskID, observation.TaskID); err != nil {
			return false, err
		}
		landed = true
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	if landed || changed {
		return true, nil
	}
	return false, nil
}

// recordPRObservationTx updates the delivery's single observation row and
// inserts each Notice once per kind, PR and head. It reports whether the row
// or any Notice changed.
func recordPRObservationTx(ctx context.Context, tx *writeTx, repo string, observation PRObservation, notices []Notice, taskType string, done bool, message string) (bool, error) {
	var previous PRObservation
	err := tx.QueryRowContext(ctx, `SELECT id, project_id, task_id, pr_url, head_sha, state, checks, review, mergeable, merge_commit, merged_into, observed_at FROM deliveries WHERE task_id=? AND repo=?`, observation.TaskID, repo).
		Scan(&previous.ID, &previous.ProjectID, &previous.TaskID, &previous.PRURL, &previous.HeadSHA, &previous.State, &previous.Checks, &previous.Review, &previous.Mergeable, &previous.MergeCommit, &previous.MergedInto, &previous.ObservedAt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if previous.PRURL == observation.PRURL && observation.ObservedAt < previous.ObservedAt {
		return false, nil
	}
	changed := !samePRObservation(previous, observation)
	if _, err := tx.ExecContext(ctx, `INSERT INTO deliveries(project_id, task_id, repo, pr_url, head_sha, state, checks, review, mergeable, merge_commit, merged_into, observed_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(task_id, repo) DO UPDATE SET pr_url=excluded.pr_url, head_sha=excluded.head_sha, state=excluded.state, checks=excluded.checks, review=excluded.review, mergeable=excluded.mergeable, merge_commit=excluded.merge_commit, merged_into=excluded.merged_into, observed_at=excluded.observed_at`,
		observation.ProjectID, observation.TaskID, repo, observation.PRURL, observation.HeadSHA, observation.State, observation.Checks, observation.Review, observation.Mergeable, observation.MergeCommit, observation.MergedInto, observation.ObservedAt); err != nil {
		return false, err
	}
	for _, notice := range notices {
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM inbox i WHERE i.task_id=? AND i.kind=? AND json_extract(i.data_json,'$.url')=? AND COALESCE(json_extract(i.data_json,'$.head_sha'),'')=? AND CASE WHEN EXISTS(SELECT 1 FROM projects p WHERE p.id=? AND p.kind='repo') THEN COALESCE(json_extract(i.data_json,'$.repo'),'')='' ELSE COALESCE(json_extract(i.data_json,'$.repo'),'')=? END AND (i.kind<>'pr_review_comments' OR json_extract(i.data_json,'$.comment_id')=json_extract(?,'$.comment_id')))`, observation.TaskID, notice.Kind, observation.PRURL, observation.HeadSHA, observation.ProjectID, repo, notice.DataJSON).Scan(&exists); err != nil {
			return false, err
		}
		if exists {
			continue
		}
		if err := insertNoticeTx(ctx, tx, notice); err != nil {
			return false, err
		}
		changed = true
		if notice.Kind == "pr_checks_failed" && message != "" && taskType == "change" && done {
			if _, err := tx.ExecContext(ctx, `INSERT INTO messages(task_id, body, created_at, status, wait_for_idle) VALUES (?, ?, ?, 'queued', 1)`, observation.TaskID, message, time.Now().UnixMilli()); err != nil {
				return false, err
			}
		}
	}
	return changed, nil
}
