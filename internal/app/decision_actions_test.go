package app

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/cli"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

func markPRFixtureWorkerExited(fake *herdr.Fake) {
	fake.SnapshotValue.Agents = nil
	for index := range fake.SnapshotValue.Panes {
		if fake.SnapshotValue.Panes[index].PaneID == "w2:p1" {
			fake.SnapshotValue.Panes[index].Agent = ""
			fake.SnapshotValue.Panes[index].AgentStatus = ""
		}
	}
	fake.Results["pane.process_info"] = []byte(`{"process_info":{"pane_id":"w2:p1","shell_pid":4242,"foreground_process_group_id":4242,"foreground_processes":[]}}`)
}

func TestApprovedDiscardRequiresQuoteBeforeDestructiveWork(t *testing.T) {
	f := newPRMergeFixture(t, "local", stateFailed)
	defer f.db.Close()
	ctx := context.Background()
	sandbox := attachPRFixtureSandbox(t, f)
	if err := declareForTest(ctx, f.db, f.task.ID, "failed"); err != nil {
		t.Fatal(err)
	}
	task, err := f.db.Task(ctx, f.project.ID, "t1")
	if err != nil {
		t.Fatal(err)
	}
	f.task = task
	cfg, err := config.Load(f.home, f.project.Name)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.service.teardownTask(ctx, f.db, f.project, cfg, f.task, true, "")
	commandError, ok := err.(*axi.Error)
	if !ok || commandError.Code != "discard_needs_quote" || commandError.Retryable {
		t.Fatalf("missing-quote discard refusal = %#v, want non-retryable discard_needs_quote", err)
	}
	current, err := f.db.Task(ctx, f.project.ID, "t1")
	if err != nil || legacyState(current) != stateFailed {
		t.Fatalf("Task after refusal = %#v, %v", current, err)
	}
	currentSandbox, err := f.db.SandboxByTask(ctx, f.task.ID)
	if err != nil || currentSandbox.ID != sandbox.ID || currentSandbox.State != "held" {
		t.Fatalf("Sandbox after refusal = %#v, %v", currentSandbox, err)
	}
	if _, err := os.Stat(f.worktree); err != nil {
		t.Fatalf("worktree after refusal: %v", err)
	}
	if got := strings.TrimSpace(gitTest(t, f.repo, "rev-parse", "refs/heads/posse/t1")); got != f.headSHA {
		t.Fatalf("branch after refusal = %s, want %s", got, f.headSHA)
	}
	hasApproval, err := f.db.HasApproval(ctx, f.task.ID, "discard")
	if err != nil || hasApproval {
		t.Fatalf("illegal discard recorded approval: has=%v err=%v", hasApproval, err)
	}
	notices, err := f.db.Notices(ctx, f.project.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if countNoticeKind(notices, "teardown_incomplete") != 0 {
		t.Fatalf("deterministic refusal raised an incomplete Teardown Notice: %#v", notices)
	}
}

func TestTeardownDiscardIncompletePreservesNonRetryableStepError(t *testing.T) {
	f := newPRMergeFixture(t, "local", store.StateActive)
	defer f.db.Close()
	cause := cli.Fail("ownership_uncertain", "another Worker owns the pane", "Preserve the other Worker")
	err := f.service.teardownDiscardIncomplete(context.Background(), f.db, f.project, f.task, "pane closure", cause)
	commandError, ok := err.(*axi.Error)
	if !ok || commandError.Code != "teardown_incomplete" || commandError.Retryable {
		t.Fatalf("non-retryable discard refusal = %#v, want non-retryable teardown_incomplete", err)
	}
	if !strings.Contains(strings.Join(commandError.Help, " "), "pane closure") {
		t.Fatalf("non-retryable discard error did not name its blocking step: %#v", commandError.Help)
	}
}

func TestTeardownIncompletePreservesNonRetryableStepError(t *testing.T) {
	f := newPRMergeFixture(t, "local", store.StateActive)
	defer f.db.Close()
	cause := cli.Fail("ownership_uncertain", "the pane belongs to another Worker", "Preserve the other Worker")
	err := f.service.teardownIncomplete(context.Background(), f.db, f.project, f.task, "pane inspection", cause)
	commandError, ok := err.(*axi.Error)
	if !ok || commandError.Code != "teardown_incomplete" || commandError.Retryable {
		t.Fatalf("non-retryable pane refusal = %#v, want non-retryable teardown_incomplete", err)
	}
	if !strings.Contains(strings.Join(commandError.Help, " "), "pane inspection") {
		t.Fatalf("non-retryable teardown error did not name its blocking step: %#v", commandError.Help)
	}
}
