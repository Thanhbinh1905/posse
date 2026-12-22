package store

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestIntentPayloadUpdateRequiresCurrentOwner(t *testing.T) {
	db, err := openAtWithBusyTimeout(filepath.Join(t.TempDir(), "posse.db"), storeOpenMigrationBudget, sqliteBusyTimeoutMillis*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	project, err := db.CreateProject(ctx, "shop", "/repo", "main")
	if err != nil {
		t.Fatal(err)
	}
	taskID, err := db.CreateTask(ctx, project.ID, Task{Seq: 1, Type: "change", Title: "discard identities", MergeMode: "local"})
	if err != nil {
		t.Fatal(err)
	}
	owner := os.Getpid()
	if err := db.StartAction(ctx, project.ID, taskID, "teardown", "started", `{}`, owner); err != nil {
		t.Fatal(err)
	}
	intent, err := db.ActionByTask(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	payload := `{"discard":true,"user_quote":"destroy t3 now"}`
	if err := db.UpdateActionPayload(ctx, intent.ID, owner, payload); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateActionPayload(ctx, intent.ID, owner+1, `{"worker":"replacement"}`); !errors.Is(err, ErrActionOwned) {
		t.Fatalf("non-owner payload update = %v, want ErrActionOwned", err)
	}
	current, err := db.ActionByTask(ctx, taskID)
	if err != nil || current.PayloadJSON != payload || current.Step != "started" {
		t.Fatalf("retained payload changed: %#v %v", current, err)
	}
	if err := db.FinishAction(ctx, intent.ID, owner); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateActionPayload(ctx, intent.ID, owner, payload); !errors.Is(err, ErrActionOwned) {
		t.Fatalf("finished intent payload update = %v, want ErrActionOwned", err)
	}
}

func TestDiscardApprovalForIntentPinsFirstBranchTip(t *testing.T) {
	db, err := openAtWithBusyTimeout(filepath.Join(t.TempDir(), "posse.db"), storeOpenMigrationBudget, sqliteBusyTimeoutMillis*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	project, err := db.CreateProject(ctx, "shop", "/repo", "main")
	if err != nil {
		t.Fatal(err)
	}
	taskID, err := db.CreateTask(ctx, project.ID, Task{Seq: 1, Type: "change", Title: "discard approval", MergeMode: "local"})
	if err != nil {
		t.Fatal(err)
	}
	owner := os.Getpid()
	quote := "User approved the stopped Worker's final tip"
	if err := db.StartAction(ctx, project.ID, taskID, "teardown", "started", `{"discard":true,"user_quote":"`+quote+`"}`, owner); err != nil {
		t.Fatal(err)
	}
	intent, err := db.ActionByTask(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	first, err := db.RecordDiscardApprovalForAction(ctx, intent.ID, owner, taskID, quote, "approved-tip")
	if err != nil || first != "approved-tip" {
		t.Fatalf("initial discard approval = %q, %v", first, err)
	}
	retried, err := db.RecordDiscardApprovalForAction(ctx, intent.ID, owner, taskID, quote, "advanced-tip")
	if err != nil || retried != "approved-tip" {
		t.Fatalf("retried discard approval = %q, %v; want original tip", retried, err)
	}
	var count int
	var savedQuote, savedTip string
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*),MAX(user_quote),MAX(json_extract(answer_reason,'$.branch_sha')) FROM decisions WHERE origin LIKE 'authority:%' AND answer='approve' AND task_id=? AND kind='discard'`, taskID).Scan(&count, &savedQuote, &savedTip); err != nil {
		t.Fatal(err)
	}
	if count != 1 || savedQuote != quote || savedTip != "approved-tip" {
		t.Fatalf("discard approval rows = count %d, quote %q, tip %q", count, savedQuote, savedTip)
	}
	current, err := db.ActionByTask(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	var payload struct {
		Recorded  bool   `json:"discard_approval_recorded"`
		BranchSHA string `json:"discard_approval_branch_sha"`
	}
	if err := json.Unmarshal([]byte(current.PayloadJSON), &payload); err != nil || !payload.Recorded || payload.BranchSHA != "approved-tip" {
		t.Fatalf("intent discard approval marker = %#v, payload=%s, err=%v", payload, current.PayloadJSON, err)
	}
}

// #1775: a teardown that keeps failing must not add an action row each pass.
func TestFailingTeardownBacksOff(t *testing.T) {
	db, err := openAtWithBusyTimeout(filepath.Join(t.TempDir(), "posse.db"), storeOpenMigrationBudget, sqliteBusyTimeoutMillis*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	project, err := db.CreateProject(ctx, "shop", "/repo", "main")
	if err != nil {
		t.Fatal(err)
	}
	taskID, err := db.CreateTask(ctx, project.ID, Task{Seq: 1, Type: "change", Title: "stuck teardown", MergeMode: "local"})
	if err != nil {
		t.Fatal(err)
	}
	for range teardownFailureLimit {
		if err := db.StartAction(ctx, project.ID, taskID, "teardown", "started", `{}`, os.Getpid()); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE actions SET state='failed' WHERE task_id=? AND state='pending'`, taskID); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.StartAction(ctx, project.ID, taskID, "teardown", "started", `{}`, os.Getpid()); !errors.Is(err, ErrTeardownBackoff) {
		t.Fatalf("teardown after %d failures = %v, want ErrTeardownBackoff", teardownFailureLimit, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE actions SET updated_at=updated_at-?`, TeardownBackoff.Milliseconds()); err != nil {
		t.Fatal(err)
	}
	if err := db.StartAction(ctx, project.ID, taskID, "teardown", "started", `{}`, os.Getpid()); err != nil {
		t.Fatalf("teardown after the backoff = %v", err)
	}
}
