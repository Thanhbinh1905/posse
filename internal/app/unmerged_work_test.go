package app

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/store"
)

func TestTeardownAllowsLocalBranchAlreadyContainedInTargetE2E(t *testing.T) {
	fixture := newPRMergeFixture(t, "local", store.StateDone)
	attachPRFixtureSandbox(t, fixture)
	gitTest(t, fixture.repo, "branch", "release", "main")
	target := filepath.Join(fixture.root, "target")
	gitTest(t, fixture.repo, "worktree", "add", target, "release")
	gitTest(t, target, "merge", "--ff-only", "refs/heads/posse/t1")
	if _, err := fixture.db.ExecContext(context.Background(), `UPDATE tasks SET target_branch='release' WHERE id=?`, fixture.task.ID); err != nil {
		t.Fatal(err)
	}
	removeFixtureTaskPane(fixture)

	code, output, stderr := fixture.run("teardown", "t1")
	if code != 0 || !strings.Contains(output, "state: torn-down") {
		t.Fatalf("plain teardown of a local branch already in its target = %d, output=%s stderr=%s", code, output, stderr)
	}
	updated, err := fixture.db.TaskByID(context.Background(), fixture.project.ID, fixture.task.ID)
	if err != nil || updated.State != store.StateTornDown {
		t.Fatalf("Task after plain teardown = %#v, %v", updated, err)
	}
	tip, authorized, err := fixture.db.TaskBranchRemovalAuthorization(context.Background(), fixture.project.ID, fixture.task.ID, "refs/heads/posse/t1")
	if err != nil || !authorized || tip != fixture.headSHA {
		t.Fatalf("safe branch removal authorization = %s, %t, %v", tip, authorized, err)
	}
}

func TestTeardownAllowsLocalBranchAlreadyContainedInRemoteTargetE2E(t *testing.T) {
	fixture := newPRMergeFixture(t, "local", store.StateDone)
	attachPRFixtureSandbox(t, fixture)
	gitTest(t, fixture.repo, "branch", "release", "main")
	gitTest(t, fixture.repo, "push", "origin", "posse/t1:refs/heads/release")
	gitTest(t, fixture.repo, "fetch", "origin", "refs/heads/release:refs/remotes/origin/release")
	if _, err := fixture.db.ExecContext(context.Background(), `UPDATE tasks SET target_branch='release' WHERE id=?`, fixture.task.ID); err != nil {
		t.Fatal(err)
	}
	removeFixtureTaskPane(fixture)

	code, output, stderr := fixture.run("teardown", "t1")
	if code != 0 || !strings.Contains(output, "state: torn-down") {
		t.Fatalf("plain teardown of a local branch already in its remote-tracking target = %d, output=%s stderr=%s", code, output, stderr)
	}
	if _, err := gitOutput(context.Background(), fixture.repo, "rev-parse", "--verify", "refs/heads/posse/t1"); err == nil {
		t.Fatal("teardown kept the Task branch even though the remote-tracking target contains it")
	}
}

func TestUnmergedWorkIgnoresReclaimedSandboxCheckout(t *testing.T) {
	ctx := context.Background()
	fixture := newPRMergeFixture(t, "local", store.StateWorking)
	defer fixture.db.Close()
	attachPRFixtureSandbox(t, fixture)
	var err error
	fixture.task, err = fixture.db.TaskByID(ctx, fixture.project.ID, fixture.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	sandbox, err := fixture.db.SandboxByTask(ctx, fixture.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.UpdateTaskSandboxPath(ctx, fixture.task.ID, sandbox.ID, sandbox.Path); err != nil {
		t.Fatal(err)
	}
	fixture.task, err = fixture.db.TaskByID(ctx, fixture.project.ID, fixture.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	gitTest(t, fixture.worktree, "reset", "--hard", "main")
	gitTest(t, fixture.repo, "update-ref", "refs/heads/posse/t1", "refs/heads/main")
	previousPaneID, hadPaneID := os.LookupEnv("HERDR_PANE_ID")
	t.Setenv("HERDR_PANE_ID", fixture.task.PaneID)
	if code, output, stderr := fixture.run("signal", "done", "No change needed", "--no-change"); code != 0 {
		t.Fatalf("record no-change done Signal: %d %s %s", code, output, stderr)
	}
	if hadPaneID {
		t.Setenv("HERDR_PANE_ID", previousPaneID)
	} else if err := os.Unsetenv("HERDR_PANE_ID"); err != nil {
		t.Fatal(err)
	}
	fixture.task, err = fixture.db.TaskByID(ctx, fixture.project.ID, fixture.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := releaseSandbox(ctx, fixture.db, fixture.project, fixture.task, "warm", false); err != nil {
		t.Fatalf("release Task Sandbox: %v", err)
	}
	gitTest(t, fixture.repo, "branch", "staging", "main")
	staging := filepath.Join(fixture.root, "staging")
	gitTest(t, fixture.repo, "worktree", "add", staging, "staging")
	if err := os.WriteFile(filepath.Join(staging, "staging.txt"), []byte("staging commit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, staging, "add", "staging.txt")
	gitTest(t, staging, "commit", "-m", "staging work")
	gitTest(t, fixture.repo, "worktree", "remove", staging)
	gitTest(t, fixture.worktree, "checkout", "staging")
	if err := fixture.db.StartIntent(ctx, fixture.project.ID, fixture.task.ID, "teardown", "done:sandbox.release", `{"discard":false,"keep_branch":false}`, deadIntentProcessID); err != nil {
		t.Fatal(err)
	}
	intent, err := fixture.db.IntentByTask(ctx, fixture.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.UpdateIntentStep(ctx, intent.ID, deadIntentProcessID, "in_progress:branch.remove"); err != nil {
		t.Fatal(err)
	}
	tip := strings.TrimSpace(gitTest(t, fixture.repo, "rev-parse", "refs/heads/posse/t1"))
	recordBranchRemovalAuthorization(t, fixture, intent.ID, tip)
	gitTest(t, fixture.repo, "update-ref", "-d", "refs/heads/posse/t1", tip)
	released, err := taskSandboxReleaseComplete(ctx, fixture.db, fixture.project.ID, fixture.task)
	if err != nil || !released {
		t.Fatalf("fixture release proof = %t, task=%#v, err=%v", released, fixture.task, err)
	}
	work, err := fixture.service.unmergedWork(ctx, fixture.db, fixture.project, fixture.task)
	if err != nil || work == "" {
		t.Fatalf("fixture did not reproduce unrelated checkout work: work=%q err=%v", work, err)
	}
	otherID, err := fixture.db.CreateTask(ctx, fixture.project.ID, store.Task{Seq: 2, Type: "change", Title: "Pool reuse", State: store.StateSpawning, MergeMode: "local", Branch: "posse/t2", BaseRef: "main"})
	if err != nil {
		t.Fatal(err)
	}
	other := store.Task{ID: otherID, ProjectID: fixture.project.ID, Seq: 2, Type: "change", MergeMode: "local", Branch: "posse/t2", BaseRef: "main"}
	otherSandbox, err := acquireSandbox(ctx, fixture.db, fixture.project, other, fixture.home, "warm", nil)
	if err != nil || otherSandbox.Path == fixture.worktree {
		t.Fatalf("fresh Task checkout = %#v, %v; must differ from %s", otherSandbox, err, fixture.worktree)
	}
	if err := os.WriteFile(filepath.Join(otherSandbox.Path, "task2.txt"), []byte("Task 2 work\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, otherSandbox.Path, "add", "task2.txt")
	gitTest(t, otherSandbox.Path, "commit", "-m", "Task 2 work")
	otherHead := strings.TrimSpace(gitTest(t, otherSandbox.Path, "rev-parse", "refs/heads/posse/t2"))
	removeFixtureTaskPane(fixture)
	code, output, stderr := fixture.run("teardown", "t1")
	updated, readErr := fixture.db.TaskByID(ctx, fixture.project.ID, fixture.task.ID)
	otherUpdated, otherErr := fixture.db.TaskByID(ctx, fixture.project.ID, otherID)
	poolOwner, poolErr := fixture.db.SandboxByTask(ctx, otherID)
	if code != 0 || readErr != nil || updated.State != store.StateTornDown || otherErr != nil || otherUpdated.Branch != "posse/t2" || otherUpdated.WorktreePath != otherSandbox.Path || poolErr != nil || poolOwner.State != "held" || poolOwner.Path != otherSandbox.Path {
		t.Fatalf("teardown after Pool reassignment = %d %s %s; Task1=%s/%v Task2=%#v/%v Sandbox=%#v/%v", code, output, stderr, updated.State, readErr, otherUpdated, otherErr, poolOwner, poolErr)
	}
	if got := strings.TrimSpace(gitTest(t, otherSandbox.Path, "rev-parse", "refs/heads/posse/t2")); got != otherHead {
		t.Fatalf("Pool reassignment changed Task2 branch from %s to %s", otherHead, got)
	}
	if got := strings.TrimSpace(gitTest(t, otherSandbox.Path, "show", "refs/heads/posse/t2:task2.txt")); got != "Task 2 work" {
		t.Fatalf("Task2 branch data changed to %q", got)
	}
}

func TestTeardownDoesNotDeleteBranchWhenAuthorizationCannotPersist(t *testing.T) {
	fixture := newPRMergeFixture(t, "local", store.StateDone)
	defer fixture.db.Close()
	attachPRFixtureSandbox(t, fixture)
	gitTest(t, fixture.repo, "branch", "release", "main")
	target := filepath.Join(fixture.root, "target")
	gitTest(t, fixture.repo, "worktree", "add", target, "release")
	gitTest(t, target, "merge", "--ff-only", "refs/heads/posse/t1")
	if _, err := fixture.db.ExecContext(context.Background(), `UPDATE tasks SET target_branch='release' WHERE id=?`, fixture.task.ID); err != nil {
		t.Fatal(err)
	}
	branchTip := strings.TrimSpace(gitTest(t, fixture.repo, "rev-parse", "refs/heads/posse/t1"))
	if _, err := fixture.db.ExecContext(context.Background(), `CREATE TRIGGER reject_branch_removal_authorization BEFORE INSERT ON task_branch_removal_authorizations BEGIN SELECT RAISE(ABORT,'authorization write failed'); END`); err != nil {
		t.Fatal(err)
	}
	removeFixtureTaskPane(fixture)
	code, output, stderr := fixture.run("teardown", "t1")
	if code == 0 || !strings.Contains(output+stderr, "authorization write failed") {
		t.Fatalf("teardown did not report failed authorization persistence: %d %s %s", code, output, stderr)
	}
	if got := strings.TrimSpace(gitTest(t, fixture.repo, "rev-parse", "refs/heads/posse/t1")); got != branchTip {
		t.Fatalf("branch changed despite authorization write failure: got %s want %s", got, branchTip)
	}
}

func TestTeardownCLIRecoversBranchRemovalAuthorizedBeforeDeletion(t *testing.T) {
	fixture, intent, branchSHA := prepareBranchRemovalRetry(t)
	defer fixture.db.Close()
	recordBranchRemovalAuthorization(t, fixture, intent.ID, branchSHA)
	removeFixtureTaskPane(fixture)
	code, output, stderr := fixture.run("teardown", "t1")
	if code != 0 {
		t.Fatalf("teardown did not finish authorized branch removal: %d %s %s", code, output, stderr)
	}
	if _, err := gitOutput(context.Background(), fixture.repo, "show-ref", "--verify", "refs/heads/posse/t1"); err == nil {
		t.Fatal("authorized Task branch still exists after retry")
	}
}

func TestTeardownCLIRecoversBranchDeletionAfterInterruption(t *testing.T) {
	fixture, intent, branchSHA := prepareBranchRemovalRetry(t)
	defer fixture.db.Close()
	recordBranchRemovalAuthorization(t, fixture, intent.ID, branchSHA)
	gitTest(t, fixture.repo, "update-ref", "-d", "refs/heads/posse/t1", branchSHA)
	removeFixtureTaskPane(fixture)
	code, output, stderr := fixture.run("teardown", "t1")
	if code != 0 {
		t.Fatalf("teardown did not recognize authorized branch deletion: %d %s %s", code, output, stderr)
	}
}

func TestTeardownCLIRefusesBranchTipChangedAfterRemovalAuthorization(t *testing.T) {
	fixture, intent, branchSHA := prepareBranchRemovalRetry(t)
	defer fixture.db.Close()
	recordBranchRemovalAuthorization(t, fixture, intent.ID, branchSHA)
	staging := filepath.Join(fixture.root, "changed-tip")
	gitTest(t, fixture.repo, "worktree", "add", "--detach", staging, "main")
	if err := os.WriteFile(filepath.Join(staging, "changed-tip.txt"), []byte("new Task work\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, staging, "add", "changed-tip.txt")
	gitTest(t, staging, "commit", "-m", "new Task work")
	newTip := strings.TrimSpace(gitTest(t, staging, "rev-parse", "HEAD"))
	gitTest(t, fixture.repo, "worktree", "remove", staging)
	gitTest(t, fixture.repo, "update-ref", "refs/heads/posse/t1", newTip, branchSHA)
	removeFixtureTaskPane(fixture)
	code, output, stderr := fixture.run("teardown", "t1")
	if code == 0 || !strings.Contains(output+stderr, "Task branch changed since safe removal was authorized") {
		t.Fatalf("teardown accepted changed authorized branch tip: %d %s %s", code, output, stderr)
	}
	if got := strings.TrimSpace(gitTest(t, fixture.repo, "rev-parse", "refs/heads/posse/t1")); got != newTip {
		t.Fatalf("teardown changed Task branch from new tip %s to %s", newTip, got)
	}
}

func prepareBranchRemovalRetry(t *testing.T) (*prMergeFixture, store.Intent, string) {
	t.Helper()
	ctx := context.Background()
	fixture := newPRMergeFixture(t, "local", store.StateWorking)
	attachPRFixtureSandbox(t, fixture)
	sandbox, err := fixture.db.SandboxByTask(ctx, fixture.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.UpdateTaskSandboxPath(ctx, fixture.task.ID, sandbox.ID, sandbox.Path); err != nil {
		t.Fatal(err)
	}
	fixture.task, err = fixture.db.TaskByID(ctx, fixture.project.ID, fixture.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	gitTest(t, fixture.worktree, "reset", "--hard", "main")
	gitTest(t, fixture.repo, "update-ref", "refs/heads/posse/t1", "refs/heads/main")
	previousPaneID, hadPaneID := os.LookupEnv("HERDR_PANE_ID")
	t.Setenv("HERDR_PANE_ID", fixture.task.PaneID)
	if code, output, stderr := fixture.run("signal", "done", "No change needed", "--no-change"); code != 0 {
		t.Fatalf("record no-change done Signal: %d %s %s", code, output, stderr)
	}
	if hadPaneID {
		t.Setenv("HERDR_PANE_ID", previousPaneID)
	} else if err := os.Unsetenv("HERDR_PANE_ID"); err != nil {
		t.Fatal(err)
	}
	fixture.task, err = fixture.db.TaskByID(ctx, fixture.project.ID, fixture.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := releaseSandbox(ctx, fixture.db, fixture.project, fixture.task, "warm", false); err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.StartIntent(ctx, fixture.project.ID, fixture.task.ID, "teardown", "done:sandbox.release", `{"discard":false,"keep_branch":false}`, deadIntentProcessID); err != nil {
		t.Fatal(err)
	}
	intent, err := fixture.db.IntentByTask(ctx, fixture.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.UpdateIntentStep(ctx, intent.ID, deadIntentProcessID, "in_progress:branch.remove"); err != nil {
		t.Fatal(err)
	}
	branchSHA := strings.TrimSpace(gitTest(t, fixture.repo, "rev-parse", "refs/heads/posse/t1"))
	return fixture, intent, branchSHA
}

func recordBranchRemovalAuthorization(t *testing.T, fixture *prMergeFixture, intentID int64, branchSHA string) {
	t.Helper()
	if err := fixture.db.AuthorizeTaskBranchRemoval(context.Background(), fixture.project.ID, fixture.task.ID, intentID, "refs/heads/posse/t1", branchSHA); err != nil {
		t.Fatal(err)
	}
}

func TestTeardownCLIResumesInterruptedSandboxRelease(t *testing.T) {
	ctx := context.Background()
	fixture := newPRMergeFixture(t, "local", store.StateWorking)
	defer fixture.db.Close()
	attachPRFixtureSandbox(t, fixture)
	sandbox, err := fixture.db.SandboxByTask(ctx, fixture.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.UpdateTaskSandboxPath(ctx, fixture.task.ID, sandbox.ID, sandbox.Path); err != nil {
		t.Fatal(err)
	}
	fixture.task, err = fixture.db.TaskByID(ctx, fixture.project.ID, fixture.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	gitTest(t, fixture.worktree, "reset", "--hard", "main")
	gitTest(t, fixture.repo, "update-ref", "refs/heads/posse/t1", "refs/heads/main")
	previousPaneID, hadPaneID := os.LookupEnv("HERDR_PANE_ID")
	t.Setenv("HERDR_PANE_ID", fixture.task.PaneID)
	if code, output, stderr := fixture.run("signal", "done", "No change needed", "--no-change"); code != 0 {
		t.Fatalf("record no-change done Signal: %d %s %s", code, output, stderr)
	}
	if hadPaneID {
		t.Setenv("HERDR_PANE_ID", previousPaneID)
	} else if err := os.Unsetenv("HERDR_PANE_ID"); err != nil {
		t.Fatal(err)
	}
	fixture.task, err = fixture.db.TaskByID(ctx, fixture.project.ID, fixture.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := resetWorktree(ctx, sandbox.Path, projectRepoTarget(fixture.project), "warm", false); err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.BeginSandboxRelease(ctx, sandbox.ID, fixture.task.ID); err != nil {
		t.Fatal(err)
	}
	fixture.task, err = fixture.db.TaskByID(ctx, fixture.project.ID, fixture.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	pending, err := taskSandboxReleasePending(ctx, fixture.db, fixture.project.ID, fixture.task)
	if err != nil || !pending {
		t.Fatalf("Task in interrupted release state = pending %t, err %v", pending, err)
	}
	completed, err := taskSandboxReleaseComplete(ctx, fixture.db, fixture.project.ID, fixture.task)
	if err != nil || completed {
		t.Fatalf("pending release reported completed = %t, err %v", completed, err)
	}
	removeFixtureTaskPane(fixture)
	code, output, stderr := fixture.run("teardown", "t1")
	updated, err := fixture.db.TaskByID(ctx, fixture.project.ID, fixture.task.ID)
	if code != 0 || err != nil || updated.State != store.StateTornDown {
		t.Fatalf("teardown did not resume releasing Sandbox: code=%d output=%s stderr=%s Task=%#v err=%v", code, output, stderr, updated, err)
	}
	released, err := fixture.db.Sandboxes(ctx, fixture.project.ID)
	if err != nil || len(released) != 1 || released[0].State != "idle" || released[0].TaskID != 0 {
		t.Fatalf("Sandbox after interrupted release = %#v, %v", released, err)
	}
}

func TestTeardownCLIRefusesMissingTaskBranchWithoutRemovalEvidence(t *testing.T) {
	ctx := context.Background()
	fixture := newPRMergeFixture(t, "local", store.StateWorking)
	defer fixture.db.Close()
	attachPRFixtureSandbox(t, fixture)
	var err error
	fixture.task, err = fixture.db.TaskByID(ctx, fixture.project.ID, fixture.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	sandbox, err := fixture.db.SandboxByTask(ctx, fixture.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.UpdateTaskSandboxPath(ctx, fixture.task.ID, sandbox.ID, sandbox.Path); err != nil {
		t.Fatal(err)
	}
	fixture.task, err = fixture.db.TaskByID(ctx, fixture.project.ID, fixture.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	gitTest(t, fixture.worktree, "reset", "--hard", "main")
	gitTest(t, fixture.repo, "update-ref", "refs/heads/posse/t1", "refs/heads/main")
	previousPaneID, hadPaneID := os.LookupEnv("HERDR_PANE_ID")
	t.Setenv("HERDR_PANE_ID", fixture.task.PaneID)
	if code, output, stderr := fixture.run("signal", "done", "No change needed", "--no-change"); code != 0 {
		t.Fatalf("record no-change done Signal: %d %s %s", code, output, stderr)
	}
	if hadPaneID {
		t.Setenv("HERDR_PANE_ID", previousPaneID)
	} else if err := os.Unsetenv("HERDR_PANE_ID"); err != nil {
		t.Fatal(err)
	}
	fixture.task, err = fixture.db.TaskByID(ctx, fixture.project.ID, fixture.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := resetWorktree(ctx, sandbox.Path, projectRepoTarget(fixture.project), "warm", false); err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.BeginSandboxRelease(ctx, sandbox.ID, fixture.task.ID); err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.FinishSandboxRelease(ctx, sandbox.ID, fixture.task.ID); err != nil {
		t.Fatal(err)
	}
	fixture.task, err = fixture.db.TaskByID(ctx, fixture.project.ID, fixture.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	completed, err := taskSandboxReleaseComplete(ctx, fixture.db, fixture.project.ID, fixture.task)
	if err != nil || !completed {
		t.Fatalf("Task release state = completed %t, err %v", completed, err)
	}
	gitTest(t, fixture.repo, "branch", "-D", fixture.task.Branch)
	code, output, stderr := fixture.run("teardown", "t1")
	if code == 0 || !strings.Contains(output+stderr, "Task branch is missing") {
		t.Fatalf("teardown accepted missing Task branch based only on no-change Signal: code=%d output=%s stderr=%s", code, output, stderr)
	}
	work, err := releasedTaskWork(ctx, fixture.db, fixture.project, fixture.task)
	if err != nil || work != "Task branch is missing" {
		t.Fatalf("no removal authorization was treated as safe: work=%q err=%v", work, err)
	}
}

func TestTeardownCLIRefusesAmbiguousSandboxOwnership(t *testing.T) {
	fixture := newPRMergeFixture(t, "local", store.StateDone)
	defer fixture.db.Close()
	attachPRFixtureSandbox(t, fixture)
	task, err := fixture.db.TaskByID(context.Background(), fixture.project.ID, fixture.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	fixture.task = task
	sandbox, err := fixture.db.SandboxByTask(context.Background(), fixture.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.UpdateTaskSandboxPath(context.Background(), fixture.task.ID, sandbox.ID, sandbox.Path); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.ExecContext(context.Background(), `UPDATE mounts SET state='broken',task_id=NULL,released_at=acquired_at+1 WHERE id=?`, sandbox.ID); err != nil {
		t.Fatal(err)
	}
	code, output, stderr := fixture.run("teardown", "t1")
	if code == 0 || !strings.Contains(output+stderr, "Task Sandbox ownership is ambiguous") {
		t.Fatalf("teardown accepted ambiguous Sandbox ownership: code=%d output=%s stderr=%s", code, output, stderr)
	}
}

func TestTeardownCLIRefusesTaskCommitsAndDirtyWork(t *testing.T) {
	for _, scenario := range []string{"commit", "dirty"} {
		t.Run(scenario, func(t *testing.T) {
			fixture := newPRMergeFixture(t, "local", store.StateDone)
			defer fixture.db.Close()
			attachPRFixtureSandbox(t, fixture)
			if scenario == "commit" {
				gitTest(t, fixture.worktree, "commit", "--allow-empty", "-m", "unmerged Task work")
			} else if err := os.WriteFile(filepath.Join(fixture.worktree, "dirty.txt"), []byte("uncommitted Task work\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			code, output, stderr := fixture.run("teardown", "t1")
			if code == 0 || !strings.Contains(output+stderr, "teardown_refused") {
				t.Fatalf("teardown accepted %s Task work: code=%d output=%s stderr=%s", scenario, code, output, stderr)
			}
			task, err := fixture.db.TaskByID(context.Background(), fixture.project.ID, fixture.task.ID)
			if err != nil || task.State != store.StateDone {
				t.Fatalf("Task after refusal = %s, %v", task.State, err)
			}
		})
	}
}

func TestMergedLocalTaskHasNoUnmergedWork(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	sandbox := filepath.Join(root, "sandbox")
	home := filepath.Join(root, "posse")
	initRepo(t, repo)
	gitTest(t, repo, "branch", "release", "main")
	gitTest(t, repo, "worktree", "add", "-b", "posse/t1", sandbox, "main")
	if err := os.WriteFile(filepath.Join(sandbox, "change.txt"), []byte("change\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, sandbox, "add", "change.txt")
	gitTest(t, sandbox, "commit", "-m", "worker change")
	target := filepath.Join(root, "target")
	gitTest(t, repo, "worktree", "add", target, "release")
	gitTest(t, target, "merge", "--ff-only", "posse/t1")

	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project, err := db.CreateProject(ctx, "shop", repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	taskID, err := db.CreateTask(ctx, project.ID, store.Task{
		Seq: 1, Type: "change", Title: "Already merged",
		MergeMode: "local", Branch: "posse/t1", BaseRef: "main", TargetBranch: "release", WorktreePath: sandbox,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, taskID, store.StateSpawning, store.StateWorking, "cli", "started"); err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, taskID, store.StateWorking, store.StateDone, "worker", "finished"); err != nil {
		t.Fatal(err)
	}
	task, err := db.Task(ctx, project.ID, "t1")
	if err != nil {
		t.Fatal(err)
	}
	if work, err := testService(home, nil).unmergedWork(ctx, db, project, task); err != nil || work != "" {
		t.Fatalf("merged local Task still has unmerged work: work=%q err=%v", work, err)
	}
}

func TestNoChangeSignalAndTeardownUseOriginWhenLocalDefaultBranchIsBehind(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	remote := filepath.Join(root, "origin.git")
	sandbox := filepath.Join(root, "sandbox")
	home := filepath.Join(root, "posse")
	initRepo(t, repo)
	gitTest(t, root, "init", "--bare", remote)
	gitTest(t, repo, "remote", "add", "origin", remote)
	gitTest(t, repo, "push", "-u", "origin", "main")
	gitTest(t, repo, "fetch", "origin")

	advance := filepath.Join(root, "advance")
	gitTest(t, repo, "worktree", "add", "-b", "advance-origin", advance, "main")
	if err := os.WriteFile(filepath.Join(advance, "origin-advance.txt"), []byte("fresh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, advance, "add", "origin-advance.txt")
	gitTest(t, advance, "commit", "-m", "advance origin main")
	gitTest(t, advance, "push", "origin", "HEAD:main")
	gitTest(t, repo, "fetch", "origin")
	gitTest(t, repo, "worktree", "add", "-b", "posse/t1", sandbox, "refs/remotes/origin/main")

	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project, err := db.CreateProject(ctx, "shop", repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	taskID, err := db.CreateTask(ctx, project.ID, store.Task{
		Seq: 1, Type: "change", Title: "Already satisfied", State: store.StateSpawning,
		MergeMode: "local", Branch: "posse/t1", BaseRef: "main", WorktreePath: sandbox,
		HerdrWorkspaceID: "w2", PaneID: "w2:p1", PaneLabel: "posse:shop:t1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, taskID, store.StateSpawning, store.StateWorking, "cli", "Worker started"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HERDR_PANE_ID", "w2:p1")
	t.Chdir(sandbox)

	var output bytes.Buffer
	cli := testService(home, nil).CLI()
	cli.Out, cli.ErrOut = &output, &output
	if code := cli.Run([]string{"signal", "done", "--no-change", "Already fixed on origin/main"}); code != 0 {
		t.Fatalf("no-change Signal failed: code=%d output=%s", code, output.String())
	}
	task, err := db.Task(ctx, project.ID, "t1")
	if err != nil || task.State != store.StateDone {
		t.Fatalf("no-change Signal left Task in %s: %v", task.State, err)
	}
	if work, err := testService(home, nil).unmergedWork(ctx, db, project, task); err != nil || work != "" {
		t.Fatalf("teardown considered an origin/main Task unmerged: work=%q err=%v", work, err)
	}
}
