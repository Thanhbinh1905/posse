package store

import (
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
	PRConsecutiveFailures int
	CheckoutCheckedAt     int64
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
	heads   map[string]string
	members map[[2]string]MemberWatchError
	fetch   map[string]repoFetchFailure
}

func (db *DB) watch(id int64) *projectWatch {
	if w, ok := db.watches.Load(id); ok {
		return w.(*projectWatch)
	}
	w, _ := db.watches.LoadOrStore(id, &projectWatch{
		repos:   make(map[string]RepoWatchState),
		heads:   make(map[string]string),
		members: make(map[[2]string]MemberWatchError),
		fetch:   make(map[string]repoFetchFailure),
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

func (db *DB) ProjectWatchState(ctx context.Context, projectID int64) (ProjectWatchState, error) {
	w := db.watch(projectID)
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.state, nil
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
	w := db.watch(projectID)
	w.mu.Lock()
	defer w.mu.Unlock()
	previousFailures := w.state.PRConsecutiveFailures
	failures := 0
	if failureSummary != "" {
		failures = previousFailures + 1
	}
	if previousFailures < 3 && failures < 3 {
		w.state.PRConsecutiveFailures = failures
		return failures, nil
	}
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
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
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	w.state.PRConsecutiveFailures = failures
	return failures, nil
}

const repoFetchFailureNoticeAfter = 3

type repoFetchFailure struct {
	Repo                string `json:"repo"`
	ConsecutiveFailures int    `json:"consecutive_failures"`
	Error               string `json:"error"`
}

// RecordRepoFetchFailure increments one repository's fetch-failure streak and
// coalesces persistent failures into one Project-level Notice.
func (db *DB) RecordRepoFetchFailure(ctx context.Context, projectID int64, repo string, at int64, failure string) (int, error) {
	return db.recordFetch(ctx, projectID, repo, at, failure, false)
}

// RecordRepoFetchSuccess resets one repository's failure streak. The active
// Project Notice is acknowledged once no repository remains above the threshold,
// and one recovery Notice marks that transition.
func (db *DB) RecordRepoFetchSuccess(ctx context.Context, projectID int64, repo string, at int64) error {
	_, err := db.recordFetch(ctx, projectID, repo, at, "", true)
	return err
}
func (db *DB) recordFetch(ctx context.Context, projectID int64, repo string, at int64, failure string, success bool) (int, error) {
	w := db.watch(projectID)
	w.mu.Lock()
	defer w.mu.Unlock()
	prev := w.fetch[repo]
	count := prev.ConsecutiveFailures + 1
	if success {
		count = 0
	}
	if count < repoFetchFailureNoticeAfter && prev.ConsecutiveFailures < repoFetchFailureNoticeAfter {
		w.fetch[repo] = repoFetchFailure{repo, count, failure}
		return count, nil
	}
	var failures []repoFetchFailure
	for _, name := range slices.Sorted(maps.Keys(w.fetch)) {
		f := w.fetch[name]
		if name == repo {
			f = repoFetchFailure{repo, count, failure}
		}
		if f.ConsecutiveFailures >= repoFetchFailureNoticeAfter {
			failures = append(failures, f)
		}
	}
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if err := refreshRepoFetchFailureNoticeTx(ctx, tx, projectID, at, failures); err != nil {
		return 0, err
	}
	if len(failures) == 0 {
		data, err := json.Marshal(map[string]any{"repositories": []repoFetchFailure{prev}})
		if err != nil {
			return 0, err
		}
		name := repo
		if name == "" {
			name = "Project"
		}
		if err := insertNoticeTx(ctx, tx, Notice{ProjectID: projectID, Kind: "root_fetch_recovered", Summary: "Origin fetch recovered for " + name, DataJSON: string(data), CreatedAt: at}); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	w.fetch[repo] = repoFetchFailure{repo, count, failure}
	return count, nil
}
func refreshRepoFetchFailureNoticeTx(ctx context.Context, tx *writeTx, projectID int64, at int64, failures []repoFetchFailure) error {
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
		names = append(names, name)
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
// repository: the Project itself (repo "") or one workspace member.
func (db *DB) RecordRootBehind(ctx context.Context, projectID int64, repo string, at int64, head string, behind int, reason string) (bool, error) {
	w := db.watch(projectID)
	w.mu.Lock()
	defer w.mu.Unlock()
	previous := w.heads[repo]
	dedupeHead := head
	if dedupeHead == "" {
		dedupeHead = "error:" + reason
	}
	if dedupeHead == previous {
		return false, nil
	}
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
	_, err = db.CreateNotice(ctx, Notice{ProjectID: projectID, Kind: "root_behind", Summary: summary, DataJSON: string(data), CreatedAt: at})
	if err != nil {
		return false, err
	}
	w.heads[repo] = dedupeHead
	return true, nil
}
func (db *DB) ClearRootBehind(ctx context.Context, projectID int64, repo string, at int64) error {
	w := db.watch(projectID)
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.heads, repo)
	return nil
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
