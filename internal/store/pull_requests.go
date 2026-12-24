package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

type PRObservation struct {
	ID          int64
	ProjectID   int64
	TaskID      int64
	PRURL       string
	HeadSHA     string
	State       string
	Checks      string
	Review      string
	Mergeable   string
	MergeCommit string
	MergedInto  string
	ObservedAt  int64
}

type ProjectWatchState struct {
	CheckoutCheckedAt int64
}

type MemberWatchError struct {
	Repo      string
	Phase     string
	Error     string
	UpdatedAt int64
}

type projectWatch struct {
	mu      sync.Mutex
	state   ProjectWatchState
	repos   map[string]RepoWatchState
	members map[[2]string]MemberWatchError
}

func (db *DB) watch(id int64) *projectWatch {
	if w, ok := db.watches.Load(id); ok {
		return w.(*projectWatch)
	}
	w, _ := db.watches.LoadOrStore(id, &projectWatch{
		repos:   make(map[string]RepoWatchState),
		members: make(map[[2]string]MemberWatchError),
	})
	return w.(*projectWatch)
}

func (db *DB) RecordMemberWatchError(ctx context.Context, projectID int64, repo, phase, failure string, at int64) error {
	w := db.watch(projectID)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.members[[2]string{repo, phase}] = MemberWatchError{repo, phase, failure, at}
	return nil
}

func (db *DB) ClearMemberWatchError(ctx context.Context, projectID int64, repo, phase string) error {
	w := db.watch(projectID)
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.members, [2]string{repo, phase})
	return nil
}

func (db *DB) MemberWatchErrors(ctx context.Context, projectID int64) ([]MemberWatchError, error) {
	w := db.watch(projectID)
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Collect(maps.Values(w.members)), nil
}

func (db *DB) ProjectRepoWatchState(ctx context.Context, projectID int64, repo string) (RepoWatchState, error) {
	w := db.watch(projectID)
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.repos[repo], nil
}

func (db *DB) RecordRepoCheckout(ctx context.Context, projectID int64, repo string, at int64, status, reason string) error {
	w := db.watch(projectID)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.repos[repo] = RepoWatchState{at, status, reason}
	return nil
}

func (db *DB) RecordCheckoutAttempt(ctx context.Context, projectID int64, at int64) error {
	w := db.watch(projectID)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.state.CheckoutCheckedAt = at
	return nil
}

func (db *DB) RecordPRPoll(ctx context.Context, projectID int64, at int64, failureSummary string) (int, error) {
	tx, streaks, previous, err := db.advanceStreak(ctx, projectID, at, "pr_poll_streak", "", failureSummary)
	if err != nil || tx == nil {
		return 0, err
	}
	defer tx.Rollback()
	previousFailures, failures := previous.ConsecutiveFailures, streaks[""].ConsecutiveFailures
	if failureSummary == "" && previousFailures >= 3 {
		data, err := json.Marshal(map[string]any{"consecutive_failures": previousFailures})
		if err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE inbox SET acked_at=COALESCE(acked_at,?) WHERE project_id=? AND task_id IS NULL AND kind='pr_watch_failing'`, at, projectID); err != nil {
			return 0, err
		}
		if err := insertNoticeTx(ctx, tx, Notice{ProjectID: projectID, Kind: "pr_watch_recovered", Summary: "Pull request polling recovered", DataJSON: string(data), CreatedAt: at}); err != nil {
			return 0, err
		}
	} else if failureSummary != "" && failures >= 3 {
		data, err := json.Marshal(map[string]any{"consecutive_failures": failures, "error": failureSummary})
		if err != nil {
			return 0, err
		}
		summary := "Pull request polling failed three times: " + failureSummary
		var noticeID int64
		var existingSummary, existingData string
		err = tx.QueryRowContext(ctx, `SELECT id,summary,data_json FROM inbox WHERE project_id=? AND task_id IS NULL AND kind='pr_watch_failing' AND id>COALESCE((SELECT MAX(id) FROM inbox WHERE project_id=? AND task_id IS NULL AND kind='pr_watch_recovered'),0) ORDER BY id DESC LIMIT 1`, projectID, projectID).Scan(&noticeID, &existingSummary, &existingData)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
		if errors.Is(err, sql.ErrNoRows) {
			if failures == 3 {
				if err := insertNoticeTx(ctx, tx, Notice{ProjectID: projectID, Kind: "pr_watch_failing", Summary: summary, DataJSON: string(data), CreatedAt: at}); err != nil {
					return 0, err
				}
			}
		} else if existingSummary != summary || existingData != string(data) {
			if _, err := tx.ExecContext(ctx, `UPDATE inbox SET summary=?,data_json=? WHERE id=?`, summary, string(data), noticeID); err != nil {
				return 0, err
			}
		}
	}
	return failures, tx.Commit()
}

const repoFetchFailureNoticeAfter = 3

type failureStreak struct {
	Repo                string `json:"repo"`
	ConsecutiveFailures int    `json:"consecutive_failures"`
	Error               string `json:"error"`
}

// advanceStreak adds an attempt to repo's streak in events; no failure ends it.
// The caller commits the transaction, which is nil if repo stays healthy.
func (db *DB) advanceStreak(ctx context.Context, projectID, at int64, kind, repo, failure string) (*writeTx, map[string]failureStreak, failureStreak, error) {
	if failure == "" {
		streaks, err := failureStreaks(ctx, db, projectID, kind)
		if _, failing := streaks[repo]; !failing {
			return nil, nil, failureStreak{}, err
		}
	}
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return nil, nil, failureStreak{}, err
	}
	streaks, err := failureStreaks(ctx, tx, projectID, kind)
	previous := streaks[repo]
	if err == nil {
		_, err = tx.ExecContext(ctx, `DELETE FROM events WHERE task_id IS NULL AND kind=? AND project_id=? AND json_extract(data_json,'$.repo')=?`, kind, projectID, repo)
	}
	delete(streaks, repo)
	if err == nil && failure != "" {
		streaks[repo] = failureStreak{repo, previous.ConsecutiveFailures + 1, failure}
		_, err = tx.ExecContext(ctx, `INSERT INTO events(source,kind,project_id,data_json,received_at) VALUES('posse',?,?,json_object('repo',?,'consecutive_failures',?,'error',?),?)`, kind, projectID, repo, previous.ConsecutiveFailures+1, failure, at)
	}
	if err != nil {
		return nil, nil, failureStreak{}, errors.Join(err, tx.Rollback())
	}
	return tx, streaks, previous, nil
}

func failureStreaks(ctx context.Context, q noticeTaskQuerier, projectID int64, kind string) (map[string]failureStreak, error) {
	var data []byte
	streaks := map[string]failureStreak{}
	err := q.QueryRowContext(ctx, `SELECT json_group_object(json_extract(data_json,'$.repo'),json(data_json)) FROM events WHERE task_id IS NULL AND kind=? AND project_id=?`, kind, projectID).Scan(&data)
	if err == nil {
		err = json.Unmarshal(data, &streaks)
	}
	return streaks, err
}

// RecordRepoFetchSuccess resets one repository's failure streak. The active
// Project Notice is acknowledged once no repository remains above the threshold,
// and one recovery Notice marks that transition.
func (db *DB) RecordRepoFetchSuccess(ctx context.Context, projectID int64, repo string, at int64) error {
	_, err := db.RecordRepoFetchFailure(ctx, projectID, repo, at, "")
	return err
}

// RecordRepoFetchFailure increments one repository's fetch-failure streak and
// coalesces persistent failures into one Project Notice; "" ends the streak.
func (db *DB) RecordRepoFetchFailure(ctx context.Context, projectID int64, repo string, at int64, failure string) (int, error) {
	tx, streaks, previous, err := db.advanceStreak(ctx, projectID, at, "fetch_streak", repo, failure)
	if err != nil || tx == nil {
		return 0, err
	}
	defer tx.Rollback()
	count := streaks[repo].ConsecutiveFailures
	if count < repoFetchFailureNoticeAfter && previous.ConsecutiveFailures < repoFetchFailureNoticeAfter {
		return count, tx.Commit()
	}
	var failures []failureStreak
	for _, name := range slices.Sorted(maps.Keys(streaks)) {
		if streaks[name].ConsecutiveFailures >= repoFetchFailureNoticeAfter {
			failures = append(failures, streaks[name])
		}
	}
	if err := refreshRepoFetchFailureNoticeTx(ctx, tx, projectID, at, failures); err != nil {
		return 0, err
	}
	if len(failures) == 0 {
		data, err := json.Marshal(map[string]any{"repositories": []failureStreak{previous}})
		if err != nil {
			return 0, err
		}
		name := cmp.Or(repo, "Project")
		if err := insertNoticeTx(ctx, tx, Notice{ProjectID: projectID, Kind: "root_fetch_recovered", Summary: "Origin fetch recovered for " + name, DataJSON: string(data), CreatedAt: at}); err != nil {
			return 0, err
		}
	}
	return count, tx.Commit()
}
func refreshRepoFetchFailureNoticeTx(ctx context.Context, tx *writeTx, projectID int64, at int64, failures []failureStreak) error {
	if len(failures) == 0 {
		_, err := tx.ExecContext(ctx, `UPDATE inbox SET acked_at=COALESCE(acked_at,?) WHERE project_id=? AND kind='root_fetch_failing' AND acked_at IS NULL`, at, projectID)
		return err
	}

	data, err := json.Marshal(map[string]any{"consecutive_failures": repoFetchFailureNoticeAfter, "repositories": failures})
	if err != nil {
		return err
	}
	var names []string
	for _, failure := range failures {
		name := failure.Repo
		if name == "" {
			name = "Project"
		}
		names = append(names, name+" ("+failure.Error+")")
	}
	summary := "Origin fetch has failed for three consecutive attempts in " + strings.Join(names, ", ")
	var existingID int64
	var existingSummary, existingData string
	err = tx.QueryRowContext(ctx, `SELECT id,summary,data_json FROM inbox WHERE project_id=? AND kind='root_fetch_failing' AND id>COALESCE((SELECT MAX(id) FROM inbox WHERE project_id=? AND kind='root_fetch_recovered'),0) ORDER BY id DESC LIMIT 1`, projectID, projectID).Scan(&existingID, &existingSummary, &existingData)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if errors.Is(err, sql.ErrNoRows) {
		return insertNoticeTx(ctx, tx, Notice{ProjectID: projectID, Kind: "root_fetch_failing", Summary: summary, DataJSON: string(data), CreatedAt: at})
	}
	if existingSummary == summary && existingData == string(data) {
		return nil
	}
	_, err = tx.ExecContext(ctx, `UPDATE inbox SET summary=?,data_json=? WHERE id=?`, summary, string(data), existingID)
	return err
}

// RecordRootBehind raises one root_behind Notice per new upstream head of a
// repository: the Project itself (repo "") or one workspace member. The inbox
// remembers announced heads across processes.
func (db *DB) RecordRootBehind(ctx context.Context, projectID int64, repo string, at int64, head string, behind int, reason string) (bool, error) {
	fields := map[string]any{"upstream_head": head, "commits_behind": behind, "reason": reason}
	subject := "Project checkout"
	if repo != "" {
		fields["repo"] = repo
		subject = repo + ": checkout"
	}
	data, err := json.Marshal(fields)
	if err != nil {
		return false, err
	}
	summary := subject + " is " + strconv.Itoa(behind) + " commits behind origin: " + reason
	if head == "" {
		summary = subject + " could not sync from origin: " + reason
	}
	result, err := db.ExecContext(ctx, `INSERT INTO inbox(project_id,kind,summary,data_json,created_at) SELECT ?,'root_behind',?,?,?
WHERE NOT EXISTS(SELECT 1 FROM inbox WHERE project_id=? AND kind='root_behind' AND json_extract(data_json,'$.upstream_head')=? AND COALESCE(json_extract(data_json,'$.repo'),'')=?)`,
		projectID, summary, string(data), at, projectID, head, repo)
	if err != nil {
		return false, err
	}
	created, err := result.RowsAffected()
	return created > 0, err
}

func (db *DB) LatestPRObservation(ctx context.Context, taskID int64) (PRObservation, error) {
	var observation PRObservation
	err := db.QueryRowContext(ctx, `SELECT id, project_id, task_id, pr_url, head_sha, state, checks, review, mergeable, merge_commit, merged_into, observed_at FROM deliveries WHERE task_id=? ORDER BY id DESC LIMIT 1`, taskID).
		Scan(&observation.ID, &observation.ProjectID, &observation.TaskID, &observation.PRURL, &observation.HeadSHA, &observation.State, &observation.Checks, &observation.Review, &observation.Mergeable, &observation.MergeCommit, &observation.MergedInto, &observation.ObservedAt)
	return observation, err
}

func samePRObservation(left, right PRObservation) bool {
	return left.ProjectID == right.ProjectID && left.TaskID == right.TaskID && left.PRURL == right.PRURL && left.HeadSHA == right.HeadSHA && left.State == right.State && left.Checks == right.Checks && left.Review == right.Review && left.Mergeable == right.Mergeable && left.MergeCommit == right.MergeCommit && left.MergedInto == right.MergedInto
}

type noticeExecer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func insertNotice(ctx context.Context, execer noticeExecer, notice Notice) (sql.Result, error) {
	if notice.DataJSON == "" {
		notice.DataJSON = "{}"
	}
	createdAt := notice.CreatedAt
	if createdAt == 0 {
		createdAt = time.Now().UnixMilli()
	}
	var taskID sql.NullInt64
	if notice.TaskID != 0 {
		taskID = sql.NullInt64{Int64: notice.TaskID, Valid: true}
	}
	summary := notice.Summary
	if notice.Kind == "task_done" || notice.Kind == "task_question" || notice.Kind == "task_failed" {
		summary = capNoticeSummary(summary, noticeTaskSeq(ctx, execer.(noticeTaskQuerier), notice.TaskID))
	}
	return execer.ExecContext(ctx, `INSERT INTO inbox(project_id, task_id, kind, summary, data_json, created_at) VALUES (?, ?, ?, ?, ?, ?)`, notice.ProjectID, taskID, notice.Kind, summary, notice.DataJSON, createdAt)
}

func insertNoticeTx(ctx context.Context, tx *writeTx, notice Notice) error {
	_, err := insertNotice(ctx, tx, notice)
	return err
}

func ProjectWatchInterval(last int64, interval time.Duration, now time.Time) bool {
	return last == 0 || now.UnixMilli()-last >= interval.Milliseconds()
}
