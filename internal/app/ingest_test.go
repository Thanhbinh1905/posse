package app

import (
	"context"
	"testing"

	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

func TestAutomaticQueuedMessageWaitsWhileWorkerIsFocused(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project, err := db.CreateProject(ctx, "shop", t.TempDir(), "main")
	if err != nil {
		t.Fatal(err)
	}
	taskID, err := db.CreateTask(ctx, project.ID, store.Task{Seq: 1, Type: "change", Title: "Fix", MergeMode: "local", PaneID: "w2:p1", PaneLabel: "posse:shop:t1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, taskID, store.StateSpawning, store.StateWorking, "cli", "Worker started"); err != nil {
		t.Fatal(err)
	}
	messageID, err := db.QueueMessage(ctx, taskID, "Please keep the patch small", false)
	if err != nil {
		t.Fatal(err)
	}
	fake := herdr.NewFake()
	fake.SnapshotValue = herdr.Snapshot{FocusedPaneID: "w2:p1", Panes: []herdr.Pane{{PaneID: "w2:p1", Label: "posse:shop:t1", Agent: "claude", AgentStatus: "working", Focused: true}}}
	if err := testService(home, fake).deliverQueuedMessages(ctx, db, project, fake.SnapshotValue); err != nil {
		t.Fatal(err)
	}
	message, err := db.MessageByID(ctx, messageID)
	if err != nil || message.Status != "queued" || fake.CallCount("agent.prompt") != 0 {
		t.Fatalf("automatic delivery typed into a focused Worker: message=%#v err=%v calls=%#v", message, err, fake.Calls)
	}
}

func TestQueuedMessageDeliversWhenNextReconcileSeesIdleWorker(t *testing.T) {
	home := t.TempDir()
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	project, err := db.CreateProject(context.Background(), "shop", t.TempDir(), "main")
	if err != nil {
		t.Fatal(err)
	}
	taskID, err := db.CreateTask(context.Background(), project.ID, store.Task{Seq: 1, Type: "change", Title: "Fix", MergeMode: "local", PaneID: "w2:p1", PaneLabel: "posse:shop:t1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(context.Background(), taskID, store.StateSpawning, store.StateWorking, "cli", "Worker started"); err != nil {
		t.Fatal(err)
	}
	messageID, err := db.QueueMessage(context.Background(), taskID, "Please keep the patch small", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	fake := herdr.NewFake()
	fake.SnapshotValue = herdr.Snapshot{FocusedPaneID: "w1:p1", Panes: []herdr.Pane{
		{PaneID: "w1:p1", Label: "posse:shop:lead", Agent: "claude", AgentStatus: "working"},
		{PaneID: "w2:p1", Label: "posse:shop:t1", Agent: "claude", AgentStatus: "idle"},
	}}
	service := testService(home, fake)
	if err := service.deliverQueuedMessages(context.Background(), db, project, fake.SnapshotValue); err != nil {
		t.Fatal(err)
	}
	if fake.CallCount("agent.prompt") != 1 {
		t.Fatalf("idle Worker prompt calls = %d", fake.CallCount("agent.prompt"))
	}
	var status string
	if err := db.QueryRowContext(context.Background(), `SELECT status FROM messages WHERE id=?`, messageID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "delivered" {
		t.Fatalf("queued message state = %q", status)
	}
}
