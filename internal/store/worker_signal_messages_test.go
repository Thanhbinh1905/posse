package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

func TestTeardownAbandonsOnlySubmittingMessages(t *testing.T) {
	ctx := context.Background()
	db, err := OpenAt(filepath.Join(t.TempDir(), "posse.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project, err := db.CreateProject(ctx, "shop", "/repo", "main")
	if err != nil {
		t.Fatal(err)
	}
	taskID, err := db.CreateTask(ctx, project.ID, Task{Seq: 1, Type: "research", Title: "Investigate"})
	if err != nil {
		t.Fatal(err)
	}
	submitting, err := db.QueueMessage(ctx, taskID, "submission in flight", true)
	if err != nil {
		t.Fatal(err)
	}
	queued, err := db.QueueMessage(ctx, taskID, "queued instruction", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE messages SET status='submitting',claim_token='claimed',claimed_at=1 WHERE id=?`, submitting); err != nil {
		t.Fatal(err)
	}
	if err := db.AbandonSubmittingMessagesForTeardown(ctx, taskID); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[int64]string{submitting: "abandoned_at_teardown", queued: "queued"} {
		message, err := db.MessageByID(ctx, id)
		if err != nil || message.Status != want {
			t.Fatalf("message %d status=%q err=%v, want %q", id, message.Status, err, want)
		}
	}
	if err := db.AbandonSubmittingMessagesForTeardown(ctx, taskID); err != nil {
		t.Fatalf("repeat terminalization: %v", err)
	}
}

func TestDoneSignalRefusesUndeliveredTaskInstructions(t *testing.T) {
	for _, status := range []string{"queued", "claimed", "interrupting"} {
		t.Run(status, func(t *testing.T) {
			ctx := context.Background()
			db, err := OpenAt(filepath.Join(t.TempDir(), "posse.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()

			project, err := db.CreateProject(ctx, "shop", "/repo", "main")
			if err != nil {
				t.Fatal(err)
			}
			taskID, err := db.CreateTask(ctx, project.ID, Task{Seq: 1, Type: "research", Title: "Investigate", MergeMode: "local"})
			if err != nil {
				t.Fatal(err)
			}
			if err := db.Transition(ctx, taskID, StateSpawning, StateWorking, "cli", "started"); err != nil {
				t.Fatal(err)
			}
			messageID, err := db.QueueMessage(ctx, taskID, "Apply this instruction", true)
			if err != nil {
				t.Fatal(err)
			}
			if status != "queued" {
				if _, err := db.ExecContext(ctx, `UPDATE messages SET status=? WHERE id=?`, status, messageID); err != nil {
					t.Fatal(err)
				}
			}
			task, err := db.Task(ctx, project.ID, "t1")
			if err != nil {
				t.Fatal(err)
			}
			state, err := db.RecordWorkerSignal(ctx, task, "done", "Report ready", nil, "task_done")
			if state != "" || !errors.Is(err, ErrQueuedInstructionsPending) {
				t.Fatalf("done Signal result = %q, %v; want undelivered-instruction refusal", state, err)
			}

			updatedTask, err := db.Task(ctx, project.ID, "t1")
			if err != nil || updatedTask.State != StateWorking {
				t.Fatalf("refused done Signal changed Task state: %#v, %v", updatedTask, err)
			}
			message, err := db.MessageByID(ctx, messageID)
			if err != nil || message.Status != status {
				t.Fatalf("refused done Signal changed message: %#v, %v", message, err)
			}
			var signals, notices int
			if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM signals WHERE task_id=?`, taskID).Scan(&signals); err != nil {
				t.Fatal(err)
			}
			if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM notices WHERE task_id=?`, taskID).Scan(&notices); err != nil {
				t.Fatal(err)
			}
			if signals != 0 || notices != 0 {
				t.Fatalf("refused done Signal left records: signals=%d notices=%d", signals, notices)
			}
		})
	}
}
