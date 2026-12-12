package store

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// ValidationFixRound records one queued automatic validation instruction.
type ValidationFixRound struct {
	ID               int64  `toml:"id"`
	ChangeTaskID     int64  `toml:"ship_task_id"`
	Kind             string `toml:"kind"`
	Seq              int    `toml:"seq"`
	ExpectedBaseHead string `toml:"expected_base_head"`
	DedupeKey        string `toml:"dedupe_key"`
	MessageID        int64  `toml:"message_id"`
	CreatedAt        int64  `toml:"created_at"`
	// MemberHeads is set on historical workspace Review fix rounds.
	MemberHeads []ValidationFixMemberHead `toml:"member_heads,omitempty"`
}

// ValidationFixMemberHead is one workspace Member's expected head in a
// historical Review fix instruction.
type ValidationFixMemberHead struct {
	Repository       string `json:"repository" toml:"repository"`
	ExpectedBaseHead string `json:"expected_base_head" toml:"expected_base_head"`
	CandidateID      int64  `json:"candidate_id,omitempty" toml:"candidate_id,omitempty"`
}

// QueueValidationFixResult describes whether an automatic instruction was added.
type QueueValidationFixResult struct {
	MessageID  int64
	Seq        int
	RoundsUsed int
	Queued     bool
	Coalesced  bool
}

// ValidationContinuitySnapshot binds a done Signal to the current fix rounds.
type ValidationContinuitySnapshot struct {
	Heads         []string
	LatestRoundID int64
}

// ErrValidationHeadsChanged means a new fix instruction arrived after continuity was checked.
var ErrValidationHeadsChanged = errors.New("validation fix instructions changed while recording done")

// QueueValidationFixInstruction records a fix round and queues or extends the
// unsent validation message for the same head in one transaction.
func (db *DB) QueueValidationFixInstruction(ctx context.Context, taskID int64, kind, expectedBaseHead, dedupeKey, body string) (QueueValidationFixResult, error) {
	return db.queueValidationFixInstruction(ctx, taskID, kind, expectedBaseHead, dedupeKey, body)
}

func (db *DB) queueValidationFixInstruction(ctx context.Context, taskID int64, kind, expectedBaseHead, dedupeKey, body string) (QueueValidationFixResult, error) {
	if taskID < 1 || (kind != "gate" && kind != "ci" && kind != "review" && kind != "freshness") {
		return QueueValidationFixResult{}, fmt.Errorf("invalid validation fix task or kind")
	}
	if len(expectedBaseHead) != 40 && len(expectedBaseHead) != 64 {
		return QueueValidationFixResult{}, fmt.Errorf("expected base head must be a commit SHA")
	}
	if _, err := hex.DecodeString(expectedBaseHead); err != nil {
		return QueueValidationFixResult{}, fmt.Errorf("expected base head must be a hexadecimal commit SHA")
	}
	if strings.TrimSpace(dedupeKey) == "" || strings.TrimSpace(body) == "" {
		return QueueValidationFixResult{}, fmt.Errorf("validation fix dedupe key and body are required")
	}

	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return QueueValidationFixResult{}, err
	}
	defer tx.Rollback()
	var state, taskType string
	if err := tx.QueryRowContext(ctx, `SELECT state,type FROM tasks WHERE id=?`, taskID).Scan(&state, &taskType); err != nil {
		return QueueValidationFixResult{}, err
	}
	if taskType != "change" || !taskAcceptsInstruction(State(state), taskType) {
		return QueueValidationFixResult{}, ErrStateRace
	}

	var existingMessageID int64
	var existingExpected string
	var existingSeq int
	var existingStatus string
	err = tx.QueryRowContext(ctx, `SELECT r.expected_base_head,r.message_id,r.seq,m.status FROM validation_fix_rounds r JOIN messages m ON m.id=r.message_id WHERE r.ship_task_id=? AND r.kind=? AND r.dedupe_key=?`, taskID, kind, dedupeKey).Scan(&existingExpected, &existingMessageID, &existingSeq, &existingStatus)
	if err == nil && kind == "freshness" && existingStatus == "withdrawn" {
		prefix := dedupeKey + ":retry:"
		retryErr := tx.QueryRowContext(ctx, `SELECT r.expected_base_head,r.message_id,r.seq,m.status FROM validation_fix_rounds r JOIN messages m ON m.id=r.message_id WHERE r.ship_task_id=? AND r.kind=? AND substr(r.dedupe_key,1,?)=? ORDER BY r.seq DESC LIMIT 1`, taskID, kind, len(prefix), prefix).Scan(&existingExpected, &existingMessageID, &existingSeq, &existingStatus)
		if retryErr == nil && existingStatus != "withdrawn" {
			err = nil
		} else if retryErr != nil && !errors.Is(retryErr, sql.ErrNoRows) {
			return QueueValidationFixResult{}, retryErr
		} else {
			var maxSeq int
			if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq),0) FROM validation_fix_rounds WHERE ship_task_id=? AND kind=?`, taskID, kind).Scan(&maxSeq); err != nil {
				return QueueValidationFixResult{}, err
			}
			dedupeKey = fmt.Sprintf("%s:retry:%d", dedupeKey, maxSeq+1)
			err = sql.ErrNoRows
		}
	}
	if err == nil {
		if existingExpected != expectedBaseHead {
			return QueueValidationFixResult{}, fmt.Errorf("validation fix dedupe key %q was reused for another head", dedupeKey)
		}
		var roundsUsed int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM validation_fix_rounds WHERE ship_task_id=? AND kind=?`, taskID, kind).Scan(&roundsUsed); err != nil {
			return QueueValidationFixResult{}, err
		}
		return QueueValidationFixResult{MessageID: existingMessageID, Seq: existingSeq, RoundsUsed: roundsUsed}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return QueueValidationFixResult{}, err
	}

	var roundsUsed, lastSeq int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(MAX(seq),0) FROM validation_fix_rounds WHERE ship_task_id=? AND kind=?`, taskID, kind).Scan(&roundsUsed, &lastSeq); err != nil {
		return QueueValidationFixResult{}, err
	}
	seq := lastSeq + 1
	var messageID int64
	var coalesced bool
	var existingBody string
	err = tx.QueryRowContext(ctx, `SELECT m.id,m.body FROM validation_fix_rounds r JOIN messages m ON m.id=r.message_id WHERE r.ship_task_id=? AND r.expected_base_head=? AND m.status='queued' ORDER BY m.id LIMIT 1`, taskID, expectedBaseHead).Scan(&messageID, &existingBody)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return QueueValidationFixResult{}, err
	}
	createdAt := time.Now().UnixMilli()
	var lastDone sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT MAX(at) FROM signals WHERE task_id=? AND verb='done'`, taskID).Scan(&lastDone); err != nil {
		return QueueValidationFixResult{}, err
	}
	if lastDone.Valid && createdAt <= lastDone.Int64 {
		createdAt = lastDone.Int64 + 1
	}
	if messageID != 0 {
		updated, err := tx.ExecContext(ctx, `UPDATE messages SET body=? WHERE id=? AND status='queued'`, existingBody+"\n\n---\n\n"+strings.TrimSpace(body), messageID)
		if err != nil {
			return QueueValidationFixResult{}, err
		}
		changed, err := updated.RowsAffected()
		if err != nil {
			return QueueValidationFixResult{}, err
		}
		if changed != 1 {
			return QueueValidationFixResult{}, ErrStateRace
		}
		coalesced = true
	} else {
		result, err := tx.ExecContext(ctx, `INSERT INTO messages(task_id,body,created_at,status,wait_for_idle) VALUES(?,?,?,'queued',1)`, taskID, strings.TrimSpace(body), createdAt)
		if err != nil {
			return QueueValidationFixResult{}, err
		}
		messageID, err = result.LastInsertId()
		if err != nil {
			return QueueValidationFixResult{}, err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO validation_fix_rounds(ship_task_id,kind,seq,expected_base_head,dedupe_key,message_id,created_at) VALUES(?,?,?,?,?,?,?)`, taskID, kind, seq, expectedBaseHead, dedupeKey, messageID, createdAt); err != nil {
		return QueueValidationFixResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return QueueValidationFixResult{}, err
	}
	if err := db.PersistTask(ctx, taskID); err != nil {
		return QueueValidationFixResult{}, err
	}
	return QueueValidationFixResult{MessageID: messageID, Seq: seq, RoundsUsed: roundsUsed + 1, Queued: true, Coalesced: coalesced}, nil
}

// OutstandingValidationFixHead returns the head named by the newest automatic
// fix instruction of kind issued since the Task's most recent done Signal, or
// "" when there is none.
func (db *DB) OutstandingValidationFixHead(ctx context.Context, taskID int64, kind string) (string, error) {
	var head string
	err := db.QueryRowContext(ctx, `SELECT r.expected_base_head FROM validation_fix_rounds r JOIN messages m ON m.id=r.message_id WHERE r.ship_task_id=? AND r.kind=? AND m.status IN ('queued','claimed','interrupting','submitting','delivered') AND m.created_at>COALESCE((SELECT MAX(at) FROM signals WHERE task_id=? AND verb='done'),0) ORDER BY r.id DESC LIMIT 1`, taskID, kind, taskID).Scan(&head)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return head, err
}

func (db *DB) validationFixRoundsForTask(ctx context.Context, taskID int64) ([]ValidationFixRound, error) {
	var rounds []ValidationFixRound
	rows, err := db.QueryContext(ctx, `SELECT id,ship_task_id,kind,seq,expected_base_head,dedupe_key,message_id,created_at,member_heads_json FROM validation_fix_rounds WHERE ship_task_id=? ORDER BY kind,seq`, taskID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var value ValidationFixRound
		var memberHeads string
		if err := rows.Scan(&value.ID, &value.ChangeTaskID, &value.Kind, &value.Seq, &value.ExpectedBaseHead, &value.DedupeKey, &value.MessageID, &value.CreatedAt, &memberHeads); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if value.MemberHeads, err = unmarshalValidationMemberHeads(memberHeads); err != nil {
			_ = rows.Close()
			return nil, err
		}
		rounds = append(rounds, value)
	}
	if err := closeSnapshotRows(rows); err != nil {
		return nil, err
	}

	return rounds, nil
}

func closeSnapshotRows(rows *sql.Rows) error {
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close validation snapshot rows: %w", err)
	}
	return nil
}

func marshalValidationMemberHeads(members []ValidationFixMemberHead) (string, error) {
	if len(members) == 0 {
		return "[]", nil
	}
	encoded, err := json.Marshal(members)
	return string(encoded), err
}

func unmarshalValidationMemberHeads(encoded string) ([]ValidationFixMemberHead, error) {
	var members []ValidationFixMemberHead
	if err := json.Unmarshal([]byte(encoded), &members); err != nil {
		return nil, fmt.Errorf("invalid validation fix Member heads: %w", err)
	}
	if len(members) == 0 {
		return nil, nil
	}
	return members, nil
}

// ValidationContinuitySnapshot returns the heads named by automatic
// instructions issued since the Change Task's most recent done Signal, together
// with a revision that detects additional rounds on an already-known head.
func (db *DB) ValidationContinuitySnapshot(ctx context.Context, taskID int64) (ValidationContinuitySnapshot, error) {
	return validationContinuitySnapshot(ctx, db, taskID)
}

// ValidationExpectedBaseHeads returns the unique expected heads for callers
// that do not need to bind a done Signal to the current round revision.
func (db *DB) ValidationExpectedBaseHeads(ctx context.Context, taskID int64) ([]string, error) {
	snapshot, err := db.ValidationContinuitySnapshot(ctx, taskID)
	return snapshot.Heads, err
}

type validationRows interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func validationContinuitySnapshot(ctx context.Context, queryer validationRows, taskID int64) (ValidationContinuitySnapshot, error) {
	var snapshot ValidationContinuitySnapshot
	rows, err := queryer.QueryContext(ctx, `SELECT r.id,r.expected_base_head FROM validation_fix_rounds r JOIN messages m ON m.id=r.message_id WHERE r.ship_task_id=? AND m.status IN ('queued','claimed','interrupting','submitting','delivered') AND m.created_at>COALESCE((SELECT MAX(at) FROM signals WHERE task_id=? AND verb='done'),0) ORDER BY r.id`, taskID, taskID)
	if err != nil {
		return snapshot, err
	}
	defer rows.Close()
	seen := map[string]bool{}
	for rows.Next() {
		var id int64
		var head string
		if err := rows.Scan(&id, &head); err != nil {
			return snapshot, err
		}
		snapshot.LatestRoundID = max(snapshot.LatestRoundID, id)
		if !seen[head] {
			seen[head] = true
			snapshot.Heads = append(snapshot.Heads, head)
		}
	}
	slices.Sort(snapshot.Heads)
	return snapshot, rows.Err()
}

func sameValidationSnapshot(left, right ValidationContinuitySnapshot) bool {
	return left.LatestRoundID == right.LatestRoundID && slices.Equal(left.Heads, right.Heads)
}
