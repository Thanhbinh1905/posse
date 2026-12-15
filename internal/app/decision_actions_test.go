package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

func TestDiscardDecisionEligibilityIsScopedByKind(t *testing.T) {
	for _, test := range []struct {
		kind  string
		state store.State
		want  bool
	}{
		{kind: "recovery", state: store.StateFailed, want: true},
		{kind: "recovery", state: store.StateReported},
		{kind: "recovery", state: store.StateMerged},
		{kind: "worker_exited", state: store.StateDone, want: true},
		{kind: "worker_exited", state: store.StateReported},
		{kind: "merge_ready", state: store.StateDone, want: true},
		{kind: "merge_ready", state: store.StateMerging, want: true},
		{kind: "merge_ready", state: store.StateMerged},
		{kind: "pr_closed", state: store.StateFailed, want: true},
		{kind: "pr_closed", state: store.StateReported},
		{kind: "pr_closed", state: store.StateMerged},
		{kind: "orphan", state: store.StateReported, want: true},
		{kind: "orphan", state: store.StateMerged, want: true},
	} {
		t.Run(test.kind+"/"+string(test.state), func(t *testing.T) {
			if got := canDiscardFromDecision(test.kind, test.state); got != test.want {
				t.Fatalf("canDiscardFromDecision(%q, %q) = %t, want %t", test.kind, test.state, got, test.want)
			}
		})
	}
}

func TestAnsweredClosedPRDecisionNamesTeardownForLiveWorker(t *testing.T) {
	f := newPRMergeFixture(t, "pr", store.StateDone)
	defer f.db.Close()
	ctx := context.Background()
	attachPRFixtureSandbox(t, f)
	if code, out, stderr := f.run("merge", "t1"); code != 0 {
		t.Fatalf("merge: %s %s", out, stderr)
	}
	f.setGraphQLState(t, "CLOSED", "SUCCESS", "APPROVED", "MERGEABLE", "", f.headSHA)
	cfg, err := config.Load(f.home, f.project.Name)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.service.pollProjectPullRequests(ctx, f.db, f.project, cfg, true); err != nil {
		t.Fatal(err)
	}
	decisions, err := f.db.Decisions(ctx, f.project.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	var closed store.Decision
	for _, decision := range decisions {
		if decision.Kind == "pr_closed" {
			closed = decision
		}
	}
	if closed.ID == 0 {
		t.Fatalf("closed PR Decision absent: %#v", decisions)
	}
	if _, err := f.db.AnswerDecision(ctx, f.project.ID, closed.ID, "discard", "User approved discarding the closed PR"); err != nil {
		t.Fatal(err)
	}
	fake := f.service.Herdr.(*herdr.Fake)
	fake.SnapshotValue.Agents = []herdr.Agent{{Name: agentName(f.project.Name, f.task.Seq, 1), PaneID: f.task.PaneID}}
	fake.Results["pane.process_info"] = json.RawMessage(`{"process_info":{"pane_id":"w2:p1","shell_pid":4242,"foreground_process_group_id":4343,"foreground_processes":[]}}`)
	f.service.Herdr = &changingSnapshotAdapter{Fake: fake, snapshot: fake.SnapshotValue}
	if err := os.WriteFile(filepath.Join(f.worktree, ".git"), []byte("gitdir: /missing/pruned/gitdir\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, stderr := f.run("apply", fmt.Sprint(closed.ID))
	if code == 0 || !strings.Contains(out+stderr, "posse teardown t1 --discard --user-approved") {
		t.Fatalf("apply did not explain how to complete discard with a live Worker: %d %s %s", code, out, stderr)
	}
	task, err := f.db.Task(ctx, f.project.ID, "t1")
	if err != nil || task.State != store.StateMerging {
		t.Fatalf("refused apply changed Task: %#v %v", task, err)
	}
}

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
	f := newPRMergeFixture(t, "local", store.StateFailed)
	defer f.db.Close()
	ctx := context.Background()
	sandbox := attachPRFixtureSandbox(t, f)
	if err := f.db.Transition(ctx, f.task.ID, store.StateWorking, store.StateFailed, "worker", "Worker failed"); err != nil {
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
	if !ok || commandError.Code != "teardown_refused" || commandError.Retryable {
		t.Fatalf("missing-quote discard refusal = %#v, want non-retryable teardown_refused", err)
	}
	current, err := f.db.Task(ctx, f.project.ID, "t1")
	if err != nil || current.State != store.StateFailed {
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
	f := newPRMergeFixture(t, "local", store.StateWorking)
	defer f.db.Close()
	cause := axi.Failure("discard_live_agent", "another Worker owns the pane", false, "Preserve the other Worker")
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
	f := newPRMergeFixture(t, "local", store.StateWorking)
	defer f.db.Close()
	cause := axi.Failure("ownership_refused", "the pane belongs to another Worker", false, "Preserve the other Worker")
	err := f.service.teardownIncomplete(context.Background(), f.db, f.project, f.task, "pane inspection", cause)
	commandError, ok := err.(*axi.Error)
	if !ok || commandError.Code != "teardown_incomplete" || commandError.Retryable {
		t.Fatalf("non-retryable pane refusal = %#v, want non-retryable teardown_incomplete", err)
	}
	if !strings.Contains(strings.Join(commandError.Help, " "), "pane inspection") {
		t.Fatalf("non-retryable teardown error did not name its blocking step: %#v", commandError.Help)
	}
}

func TestTeardownIncompleteDeterministicRefusalIsNotRetryable(t *testing.T) {
	f := newPRMergeFixture(t, "local", store.StateWorking)
	defer f.db.Close()
	err := f.service.teardownIncomplete(context.Background(), f.db, f.project, f.task, "Task state update", store.ErrInvalidApprovedDiscardTransition)
	commandError, ok := err.(*axi.Error)
	if !ok || commandError.Code != "teardown_incomplete" || commandError.Retryable {
		t.Fatalf("deterministic incomplete refusal = %#v, want non-retryable teardown_incomplete", err)
	}
}
