package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

const (
	ReviewPass             = "pass"
	ReviewChangesRequested = "changes_requested"
	ReviewInconclusive     = "inconclusive"
)

var (
	ErrReviewTargetUnbound = errors.New("review task has no bound target")
	ErrReviewVerdictType   = errors.New("verdicts are valid only for Review Tasks")
)

type ReviewTarget struct {
	Repository string `toml:"repository" json:"repository"`
	Commit     string `toml:"commit" json:"commit"`
}

type ReviewVerdict struct {
	TaskID       int64
	SignalID     int64
	Verdict      string             `json:"verdict"`
	ReportSHA256 string             `json:"report_sha256"`
	Targets      []ReviewTarget     `json:"targets"`
	Reviewer     TaskLaunchIdentity `json:"reviewer"`
}

type ReviewVerdictInput struct {
	Verdict      string
	ReportSHA256 string
}

func ValidReviewVerdict(verdict string) bool {
	return verdict == ReviewPass || verdict == ReviewChangesRequested || verdict == ReviewInconclusive
}

// Pin the heads at admission. The Change branch can move before the Review finishes.
func insertReviewTargets(ctx context.Context, tx *writeTx, taskID int64, targets []ReviewTarget) error {
	data, err := json.Marshal(targets)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO events(received_at,source,name,kind,project_id,task_id,data_json)
		SELECT ?,'posse','review_started','review_started',project_id,id,? FROM tasks WHERE id=?`, time.Now().UnixMilli(), string(data), taskID)
	return err
}

func (db *DB) ReviewTargets(ctx context.Context, taskID int64) ([]ReviewTarget, error) {
	var data string
	err := db.QueryRowContext(ctx, `SELECT data_json FROM events WHERE task_id=? AND kind='review_started' AND source='posse' ORDER BY id LIMIT 1`, taskID).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var targets []ReviewTarget
	err = json.Unmarshal([]byte(data), &targets)
	return targets, err
}

func (db *DB) bindReview(ctx context.Context, task Task, d *Declaration) error {
	if task.Type != "review" {
		return ErrReviewVerdictType
	}
	input := d.Verdict
	if d.Verb != "done" || !ValidReviewVerdict(input.Verdict) || len(input.ReportSHA256) != 64 {
		return fmt.Errorf("invalid review verdict %q", input.Verdict)
	}
	targets, err := db.ReviewTargets(ctx, task.ID)
	if err != nil {
		return err
	}
	if len(targets) == 0 {
		return ErrReviewTargetUnbound
	}
	var reviewer TaskLaunchIdentity
	err = db.QueryRowContext(ctx, `SELECT task_id,launch_number,profile_name,configured_model,model_known FROM task_launch_identities WHERE task_id=? AND launch_number=?`, task.ID, task.Launches).Scan(&reviewer.TaskID, &reviewer.LaunchNumber, &reviewer.Profile, &reviewer.ConfiguredModel, &reviewer.ModelKnown)
	if err != nil {
		return err
	}
	if d.Data == nil {
		d.Data = make(map[string]any)
	}
	d.Data["verdict"], d.Data["report_sha256"] = input.Verdict, input.ReportSHA256
	d.Data["targets"], d.Data["reviewer"] = targets, reviewer
	return nil
}

// A repeated done cannot replace a verdict. Only a new Review can supersede it.
const reviewDone = `SELECT s.task_id,s.id,s.data_json FROM tasks t JOIN signals s ON s.id=(
	SELECT id FROM signals WHERE task_id=t.id AND verb='done' AND json_extract(data_json,'$.verdict') IS NOT NULL ORDER BY id LIMIT 1
) WHERE t.type='review'`

func scanReview(row interface{ Scan(...any) error }) (ReviewVerdict, error) {
	var v ReviewVerdict
	var data string
	if err := row.Scan(&v.TaskID, &v.SignalID, &data); err != nil {
		return v, err
	}
	err := json.Unmarshal([]byte(data), &v)
	return v, err
}

func (db *DB) ReviewVerdict(ctx context.Context, taskID int64) (ReviewVerdict, error) {
	v, err := scanReview(db.QueryRowContext(ctx, reviewDone+` AND t.id=?`, taskID))
	if errors.Is(err, sql.ErrNoRows) {
		return v, ErrNotFound
	}
	return v, err
}

func (db *DB) ReviewVerdictsFor(ctx context.Context, changeTaskID int64) ([]ReviewVerdict, error) {
	rows, err := db.QueryContext(ctx, reviewDone+` AND t.reviews_task_id=? ORDER BY s.id DESC`, changeTaskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var verdicts []ReviewVerdict
	for rows.Next() {
		v, err := scanReview(rows)
		if err != nil {
			return nil, err
		}
		verdicts = append(verdicts, v)
	}
	return verdicts, rows.Err()
}
