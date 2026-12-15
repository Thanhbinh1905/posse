package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// PRObservationEffect is what one observation of a pull request changes.
// WorkerMessage is queued with the first pr_checks_failed Notice of a head
// while the Task is done or merging; a working Worker learns of the failure
// when its done Signal is refused.
type PRObservationEffect struct {
	Notices        []Notice
	TransitionTo   State
	TransitionNote string
	MergedRef      string
	WorkerMessage  string
}

// RecordPRObservation stores the observation of a Task's pull request in
// place, its once-keyed Notices and its transition in one transaction. A poll
// whose Task changed PR, head or state while the forge request was in flight
// changes nothing.
func (db *DB) RecordPRObservation(ctx context.Context, observation PRObservation, effect PRObservationEffect, expected Task) (bool, error) {
	tx, err := db.beginObservationTx(ctx, observation.ProjectID)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var current Task
	if err := tx.QueryRowContext(ctx, `SELECT state, type, pr_url, gated_sha FROM tasks WHERE id=? AND project_id=?`, observation.TaskID, observation.ProjectID).Scan(&current.State, &current.Type, &current.PRURL, &current.GatedSHA); err != nil {
		return false, err
	}
	if current.PRURL != observation.PRURL || current.State != expected.State || current.GatedSHA != expected.GatedSHA || current.PRURL != expected.PRURL {
		return false, nil
	}
	changed, err := recordPRObservationTx(ctx, tx, "", observation, effect.Notices, current, effect.WorkerMessage)
	if err != nil {
		return false, err
	}
	transitioned := false
	if effect.TransitionTo != "" && transitions[current.State][effect.TransitionTo] && (effect.TransitionTo == StateMerged || current.State == StateMerging) {
		if effect.MergedRef != "" {
			if _, err := tx.ExecContext(ctx, `UPDATE tasks SET landed_ref=?, updated_at=? WHERE id=?`, effect.MergedRef, time.Now().UnixMilli(), observation.TaskID); err != nil {
				return false, err
			}
		}
		if err := transitionTx(ctx, db.queries.WithTx(tx.Tx), observation.TaskID, current.State, effect.TransitionTo, "cli", effect.TransitionNote); err != nil {
			return false, err
		}
		transitioned = true
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	if transitioned || changed {
		return true, db.PersistTask(ctx, observation.TaskID)
	}
	return false, nil
}

func (db *DB) beginObservationTx(ctx context.Context, projectID int64) (*writeTx, error) {
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return nil, err
	}
	// This write takes the lock before observers compare the stored row.
	if _, err := tx.ExecContext(ctx, `INSERT INTO project_watch_state(project_id) VALUES (?) ON CONFLICT(project_id) DO UPDATE SET pr_polled_at=pr_polled_at`, projectID); err != nil {
		tx.Rollback()
		return nil, err
	}
	return tx, nil
}

// recordPRObservationTx updates the delivery's single observation row and
// inserts each Notice once per kind, PR and head. It reports whether the row
// or any Notice changed.
func recordPRObservationTx(ctx context.Context, tx *writeTx, repo string, observation PRObservation, notices []Notice, task Task, message string) (bool, error) {
	var previous PRObservation
	err := tx.QueryRowContext(ctx, `SELECT id, project_id, task_id, pr_url, head_sha, state, checks, review, mergeable, merge_commit, observed_at FROM pr_observations WHERE task_id=? AND repo=?`, observation.TaskID, repo).
		Scan(&previous.ID, &previous.ProjectID, &previous.TaskID, &previous.PRURL, &previous.HeadSHA, &previous.State, &previous.Checks, &previous.Review, &previous.Mergeable, &previous.MergeCommit, &previous.ObservedAt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if previous.PRURL == observation.PRURL && observation.ObservedAt < previous.ObservedAt {
		return false, nil
	}
	mergeRequested, err := preserveMergeRequestedObservation(previous, &observation)
	if err != nil {
		return false, err
	}
	changed := !samePRObservation(previous, observation)
	if _, err := tx.ExecContext(ctx, `INSERT INTO pr_observations(project_id, task_id, repo, pr_url, head_sha, state, checks, review, mergeable, merge_commit, observed_at, confirmed_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(task_id, repo) DO UPDATE SET pr_url=excluded.pr_url, head_sha=excluded.head_sha, state=excluded.state, checks=excluded.checks, review=excluded.review, mergeable=excluded.mergeable, merge_commit=excluded.merge_commit, observed_at=excluded.observed_at, confirmed_at=excluded.confirmed_at`,
		observation.ProjectID, observation.TaskID, repo, observation.PRURL, observation.HeadSHA, observation.State, observation.Checks, observation.Review, observation.Mergeable, observation.MergeCommit, observation.ObservedAt, observation.ObservedAt); err != nil {
		return false, err
	}
	if mergeRequested {
		notices = filterNotices(notices, "merge_ready")
	}
	notices, err = filterMergeReadyNoticesTx(ctx, tx, observation.ProjectID, observation.TaskID, repo, task.State, notices)
	if err != nil {
		return false, err
	}
	for _, notice := range notices {
		if notice.Kind != "merge_ready" {
			var exists bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM notices WHERE task_id=? AND kind=? AND json_extract(data_json,'$.url')=? AND COALESCE(json_extract(data_json,'$.head_sha'),'')=? AND COALESCE(json_extract(data_json,'$.repo'),'')=?)`, observation.TaskID, notice.Kind, observation.PRURL, observation.HeadSHA, repo).Scan(&exists); err != nil {
				return false, err
			}
			if exists {
				continue
			}
		}
		if err := insertNoticeTx(ctx, tx, notice); err != nil {
			return false, err
		}
		changed = true
		if notice.Kind == "pr_checks_failed" && message != "" && task.Type == "change" && (task.State == StateDone || task.State == StateMerging) {
			if _, err := tx.ExecContext(ctx, `INSERT INTO messages(task_id, body, created_at, status, wait_for_idle) VALUES (?, ?, ?, 'queued', 1)`, observation.TaskID, message, time.Now().UnixMilli()); err != nil {
				return false, err
			}
		}
	}
	return changed, nil
}

func filterNotices(notices []Notice, kind string) []Notice {
	filtered := make([]Notice, 0, len(notices))
	for _, notice := range notices {
		if notice.Kind != kind {
			filtered = append(filtered, notice)
		}
	}
	return filtered
}

func preserveMergeRequestedObservation(previous PRObservation, current *PRObservation) (bool, error) {
	if current.State != "OPEN" || previous.PRURL != current.PRURL || previous.HeadSHA != current.HeadSHA {
		return false, nil
	}
	var previousChecks map[string]json.RawMessage
	if err := json.Unmarshal([]byte(previous.Checks), &previousChecks); err != nil {
		return false, nil
	}
	var requested bool
	if err := json.Unmarshal(previousChecks["merge_requested"], &requested); err != nil || !requested {
		return false, nil
	}
	var currentChecks map[string]json.RawMessage
	if err := json.Unmarshal([]byte(current.Checks), &currentChecks); err != nil || currentChecks == nil {
		return false, errors.New("invalid PR checks while preserving a merge request")
	}
	currentChecks["merge_requested"] = json.RawMessage("true")
	encoded, err := json.Marshal(currentChecks)
	if err != nil {
		return false, err
	}
	current.Checks = string(encoded)
	return true, nil
}
