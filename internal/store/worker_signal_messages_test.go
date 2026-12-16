package store

import (
	"context"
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
