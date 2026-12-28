package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var ErrActionOwned = errors.New("task already has an active action")

// A Task whose teardown failed teardownFailureLimit times within
// TeardownBackoff starts no new teardown until the oldest of them ages out,
// so a teardown that keeps failing cannot add an action row on every pass.
const (
	TeardownBackoff      = 10 * time.Minute
	teardownFailureLimit = 10
)

var ErrTeardownBackoff = fmt.Errorf("the teardown of this Task failed %d times in the last %s", teardownFailureLimit, TeardownBackoff)

type Action struct {
	ID               int64
	ProjectID        int64
	TaskID           int64
	Command          string
	Step             string
	ProcessID        int
	ProcessBootID    string
	ProcessStartTime string
	UpdatedAt        int64
	PayloadJSON      string
}

func (db *DB) StartAction(ctx context.Context, projectID, taskID int64, command, step, payload string, processID int) error {
	if command == "" || step == "" || processID < 1 {
		return fmt.Errorf("intent command, step and process id are required")
	}
	if payload == "" {
		payload = "{}"
	}
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var state State
	if err := tx.QueryRowContext(ctx, `SELECT state FROM tasks WHERE id=? AND project_id=?`, taskID, projectID).Scan(&state); err != nil {
		return err
	}
	if state == StateClosed && command != "teardown" {
		return ErrStateRace
	}
	if command == "teardown" {
		var failures int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM actions WHERE task_id=? AND command='teardown' AND state='failed' AND MAX(updated_at,finished_at)>?`, taskID, time.Now().Add(-TeardownBackoff).UnixMilli()).Scan(&failures); err != nil {
			return err
		}
		if failures >= teardownFailureLimit {
			return ErrTeardownBackoff
		}
	}
	if command == "relaunch" {
		var claim struct {
			LimitID int64 `json:"usage_limit"`
			Message int64 `json:"message"`
			Launch  int   `json:"previous_launch"`
		}
		if err := json.Unmarshal([]byte(payload), &claim); err != nil {
			return err
		}
		if claim.LimitID != 0 {
			var eligible bool
			err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tasks t WHERE t.id=? AND t.state='active' AND t.launches=?
 AND NOT EXISTS(SELECT 1 FROM actions a WHERE a.task_id=t.id AND a.kind='relaunch' AND json_extract(a.payload_json,'$.usage_limit')=?))`, taskID, claim.Launch, claim.LimitID).Scan(&eligible)
			if err != nil {
				return err
			}
			if !eligible {
				return ErrStateRace
			}
		}
		if claim.Message != 0 {
			var eligible bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tasks t JOIN messages m ON m.task_id=t.id WHERE t.id=? AND t.launches=?
 AND `+currentDoneSQL+` AND NOT (`+taskMergedSQL+`) AND m.id=? AND m.status='queued')`, taskID, claim.Launch, claim.Message).Scan(&eligible); err != nil {
				return err
			}
			if !eligible {
				return ErrStateRace
			}
		}
	}
	bootID, startTime, _ := ProcessIdentityForPID(processID)
	_, err = tx.ExecContext(ctx, `INSERT INTO actions(project_id,task_id,command,step,owner_pid,owner_boot_id,owner_start_time,updated_at,payload_json) VALUES(?,?,?,?,?,?,?,?,?)`, projectID, taskID, command, step, processID, bootID, startTime, time.Now().UnixMilli(), payload)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (db *DB) ActionByTask(ctx context.Context, taskID int64) (Action, error) {
	var intent Action
	err := db.QueryRowContext(ctx, `SELECT id,project_id,task_id,command,step,owner_pid,owner_boot_id,owner_start_time,updated_at,payload_json FROM actions WHERE state='pending' AND task_id=? ORDER BY id LIMIT 1`, taskID).Scan(&intent.ID, &intent.ProjectID, &intent.TaskID, &intent.Command, &intent.Step, &intent.ProcessID, &intent.ProcessBootID, &intent.ProcessStartTime, &intent.UpdatedAt, &intent.PayloadJSON)
	return intent, err
}

func (db *DB) Actions(ctx context.Context, projectID int64) ([]Action, error) {
	rows, err := db.QueryContext(ctx, `SELECT id,project_id,task_id,command,step,owner_pid,owner_boot_id,owner_start_time,updated_at,payload_json FROM actions WHERE state='pending' AND project_id=? ORDER BY updated_at,id`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var intents []Action
	for rows.Next() {
		var intent Action
		if err := rows.Scan(&intent.ID, &intent.ProjectID, &intent.TaskID, &intent.Command, &intent.Step, &intent.ProcessID, &intent.ProcessBootID, &intent.ProcessStartTime, &intent.UpdatedAt, &intent.PayloadJSON); err != nil {
			return nil, err
		}
		intents = append(intents, intent)
	}
	return intents, rows.Err()
}

func (db *DB) updateOwnedAction(ctx context.Context, query string, args ...any) error {
	result, err := db.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed != 1 {
		return ErrActionOwned
	}
	return nil
}

func (db *DB) UpdateActionStep(ctx context.Context, intentID int64, processID int, step string) error {
	return db.updateOwnedAction(ctx, `UPDATE actions SET step=?,updated_at=? WHERE id=? AND owner_pid=? AND state='pending'`, step, time.Now().UnixMilli(), intentID, processID)
}

// UpdateActionPayload records retained cancellation identities before signals.
func (db *DB) UpdateActionPayload(ctx context.Context, intentID int64, processID int, payload string) error {
	return db.updateOwnedAction(ctx, `UPDATE actions SET payload_json=?,updated_at=? WHERE id=? AND owner_pid=? AND state='pending'`, payload, time.Now().UnixMilli(), intentID, processID)
}

// RecordDiscardApprovalForAction pins the first post-stop branch tips for an
// interrupted discard. The approval row and intent payload commit atomically,
// so retrying approval.record cannot authorize later branch movement.
func (db *DB) RecordDiscardApprovalForAction(ctx context.Context, intentID int64, processID int, taskID int64, quote, branchSHA string) (string, error) {
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var recordedTaskID int64
	var recordedProcessID int
	var payloadJSON string
	if err := tx.QueryRowContext(ctx, `SELECT task_id,owner_pid,payload_json FROM actions WHERE id=?`, intentID).Scan(&recordedTaskID, &recordedProcessID, &payloadJSON); err != nil {
		return "", err
	}
	if recordedTaskID != taskID || recordedProcessID != processID {
		return "", ErrActionOwned
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal([]byte(payloadJSON), &payload); err != nil {
		return "", err
	}
	if payload == nil {
		return "", fmt.Errorf("discard intent payload must be a JSON object")
	}
	var intentQuote string
	if err := json.Unmarshal(payload["user_quote"], &intentQuote); err != nil || intentQuote != quote {
		return "", fmt.Errorf("discard approval does not match the User quote recorded in its intent")
	}
	if strings.TrimSpace(quote) == "" {
		return "", fmt.Errorf("discard requires User approval")
	}
	var recorded bool
	if raw := payload["discard_approval_recorded"]; len(raw) > 0 {
		if err := json.Unmarshal(raw, &recorded); err != nil {
			return "", err
		}
	}
	if recorded {
		var approvedSHA string
		if err := json.Unmarshal(payload["discard_approval_branch_sha"], &approvedSHA); err != nil {
			return "", err
		}
		if err := tx.Commit(); err != nil {
			return "", err
		}
		return approvedSHA, nil
	}
	if _, err := tx.ExecContext(ctx, recordAuthoritySQL, "discard", quote, "user", branchSHA, "", "", time.Now().UnixMilli(), taskID); err != nil {
		return "", err
	}
	payload["discard_approval_recorded"] = json.RawMessage("true")
	branchSHAJSON, err := json.Marshal(branchSHA)
	if err != nil {
		return "", err
	}
	payload["discard_approval_branch_sha"] = branchSHAJSON
	updated, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	result, err := tx.ExecContext(ctx, `UPDATE actions SET payload_json=?,updated_at=? WHERE id=? AND owner_pid=? AND state='pending'`, string(updated), time.Now().UnixMilli(), intentID, processID)
	if err != nil {
		return "", err
	}
	changed, err := result.RowsAffected()
	if err != nil || changed != 1 {
		if err != nil {
			return "", err
		}
		return "", ErrActionOwned
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return branchSHA, nil
}

func (db *DB) ClaimAction(ctx context.Context, intentID int64, oldProcessID, newProcessID int, step string) (bool, error) {
	bootID, startTime, _ := ProcessIdentityForPID(newProcessID)
	result, err := db.ExecContext(ctx, `UPDATE actions SET owner_pid=?,owner_boot_id=?,owner_start_time=?,step=?,updated_at=? WHERE id=? AND owner_pid=? AND state='pending'`, newProcessID, bootID, startTime, step, time.Now().UnixMilli(), intentID, oldProcessID)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed == 1, err
}

// ProcessAlive reports whether pid exists. EPERM means it runs but this
// process may not signal it.
func ProcessAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func (action Action) OwnerAlive() bool {
	if action.ProcessID < 1 || !ProcessAlive(action.ProcessID) {
		return false
	}
	if action.ProcessBootID == "" || action.ProcessStartTime == "" {
		return true
	}
	bootID, startTime, err := ProcessIdentityForPID(action.ProcessID)
	return err == nil && bootID == action.ProcessBootID && startTime == action.ProcessStartTime
}

func ProcessIdentityForPID(pid int) (string, string, error) {
	if pid < 1 {
		return "", "", fmt.Errorf("process id must be positive")
	}
	statData, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return "", "", err
	}
	closeParen := strings.LastIndexByte(string(statData), ')')
	if closeParen < 0 || closeParen+1 >= len(statData) {
		return "", "", fmt.Errorf("invalid process stat for %d", pid)
	}
	fields := strings.Fields(string(statData[closeParen+1:]))
	if len(fields) <= 19 {
		return "", "", fmt.Errorf("process stat for %d has no start time", pid)
	}
	return BootID(), fields[19], nil
}

// BootID identifies this start of the machine, or is empty without /proc.
func BootID() string {
	data, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
	return strings.TrimSpace(string(data))
}

func (db *DB) FinishAction(ctx context.Context, intentID int64, processID int) error {
	return db.endAction(ctx, intentID, processID, "done")
}

// FailReopen ends a relaunch that could not bring back a done Task's Worker.
// Only a relaunch makes a done stale, so the new command keeps the done current.
func (db *DB) FailReopen(ctx context.Context, actionID int64, processID int) error {
	return db.updateOwnedAction(ctx, `UPDATE actions SET state='failed',command='reopen',finished_at=? WHERE id=? AND owner_pid=? AND state='pending'`, time.Now().UnixMilli(), actionID, processID)
}

// ReopenAttempts returns the Task's newest queued message and how many reopens
// for it failed.
func (db *DB) ReopenAttempts(ctx context.Context, taskID int64) (messageID int64, failures int, err error) {
	err = db.QueryRowContext(ctx, `SELECT m.id,(SELECT COUNT(*) FROM actions a WHERE a.task_id=m.task_id AND a.command='reopen' AND json_extract(a.payload_json,'$.message')=m.id)
 FROM messages m WHERE m.task_id=? AND m.status='queued' ORDER BY m.id DESC LIMIT 1`, taskID).Scan(&messageID, &failures)
	return messageID, failures, err
}

// RefuseAction ends an action whose command refused to run, so nothing
// retries it.
func (db *DB) RefuseAction(ctx context.Context, intentID int64, processID int) error {
	return db.endAction(ctx, intentID, processID, "failed")
}

func (db *DB) endAction(ctx context.Context, intentID int64, processID int, state string) error {
	return db.updateOwnedAction(ctx, `UPDATE actions SET state=?,finished_at=? WHERE id=? AND owner_pid=? AND state='pending'`, state, time.Now().UnixMilli(), intentID, processID)
}

func isUniqueConstraint(err error) bool {
	return strings.Contains(err.Error(), "UNIQUE constraint failed") || strings.Contains(err.Error(), "PRIMARY KEY constraint failed")
}

// PartialAction ends a merge action that merged some members but not all.
func (db *DB) PartialAction(ctx context.Context, intentID int64, processID int) error {
	return db.endAction(ctx, intentID, processID, "partial")
}
