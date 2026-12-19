package store

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

// QueueValidationFixResult describes whether an automatic instruction was added.
type QueueValidationFixResult struct {
	MessageID  int64
	Seq        int
	RoundsUsed int
	Queued     bool
	Coalesced  bool
}

// QueueValidationFixInstruction records a fix round and queues or extends the
// unsent validation message for the same head in one transaction.
func (db *DB) QueueValidationFixInstruction(ctx context.Context, taskID int64, kind, expectedBaseHead, dedupeKey, body string) (QueueValidationFixResult, error) {
	return db.queueValidationFixInstruction(ctx, taskID, kind, expectedBaseHead, dedupeKey, body)
}

func (db *DB) queueValidationFixInstruction(ctx context.Context, taskID int64, kind, expectedBaseHead, dedupeKey, body string) (QueueValidationFixResult, error) {
	if taskID < 1 || (kind != "gate" && kind != "ci" && kind != "review") {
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
	if taskType != "change" || State(state) != StateActive {
		return QueueValidationFixResult{}, ErrStateRace
	}

	var existingMessageID int64
	var existingExpected string
	var existingSeq int
	err = tx.QueryRowContext(ctx, `SELECT expected_base_head,message_id,seq FROM validation_fix_rounds WHERE ship_task_id=? AND kind=? AND dedupe_key=?`, taskID, kind, dedupeKey).Scan(&existingExpected, &existingMessageID, &existingSeq)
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
