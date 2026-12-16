//go:build e2e

package e2e

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func endReviewIdentityTask(t *testing.T, fixture *prLifecycleFixture, taskID, state string) {
	t.Helper()
	task, err := fixture.db.Task(context.Background(), fixture.project.ID, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if err := declareForTest(context.Background(), fixture.db, task.ID, state); err != nil {
		t.Fatal(err)
	}
	if state == "lost" {
		if _, err := fixture.db.ExecContext(context.Background(), `UPDATE tasks SET agent_status=? WHERE id=?`, "no_pane", task.ID); err != nil {
			t.Fatal(err)
		}
	}
}

func TestEndedReviewTaskTeardownPreservesFindingsAndReport(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"failed", "lost"} {
		t.Run(state, func(t *testing.T) {
			fixture := reviewIdentityFixture(t)
			if code, output := startReviewIdentityTask(t, fixture, "Author", "author", ""); code != 0 {
				t.Fatalf("start author Task: %s", output)
			}
			if code, output := startReviewIdentityTask(t, fixture, "Review", "reviewer", "t1"); code != 0 {
				t.Fatalf("start Review Task: %s", output)
			}
			artifactDir := filepath.Join(fixture.home, "projects", fixture.project.Name, "tasks", "t2")
			if err := os.MkdirAll(artifactDir, 0o700); err != nil {
				t.Fatal(err)
			}
			artifacts := map[string]string{
				"findings.json": `{"schema":"posse.review-findings.v1","patterns":[],"resolutions":[]}`,
				"report.md":     "Review evidence.\n",
			}
			for name, contents := range artifacts {
				if err := os.WriteFile(filepath.Join(artifactDir, name), []byte(contents), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			endReviewIdentityTask(t, fixture, "t2", state)
			if code, output := runReviewIdentityCLI(t, fixture, "teardown", "t2"); code != 0 || !strings.Contains(output, "torn-down") {
				t.Fatalf("teardown of %s Review Task without --discard: code=%d %s", state, code, output)
			}
			task, err := fixture.db.Task(context.Background(), fixture.project.ID, "t2")
			if err != nil || legacyState(task) != "torn-down" {
				t.Fatalf("%s Review Task state after teardown = %q, %v", state, task.State, err)
			}
			for name, want := range artifacts {
				contents, err := os.ReadFile(filepath.Join(artifactDir, name))
				if err != nil || string(contents) != want {
					t.Errorf("%s after %s Review Task teardown = %q, %v; want %q", name, state, contents, err, want)
				}
			}
		})
	}
}

func TestTeardownReclaimsScratchWorktreesReviewBranchAndSubmittingMessage(t *testing.T) {
	t.Parallel()
	fixture := reviewIdentityFixture(t)
	if code, output := startReviewIdentityTask(t, fixture, "Author", "author", ""); code != 0 {
		t.Fatalf("start author Task: %s", output)
	}
	if code, output := startReviewIdentityTask(t, fixture, "Review", "reviewer", "t1"); code != 0 {
		t.Fatalf("start Review Task: %s", output)
	}
	ctx := context.Background()
	task, err := fixture.db.Task(ctx, fixture.project.ID, "t2")
	if err != nil {
		t.Fatal(err)
	}
	mainSHA := strings.TrimSpace(gitTest(t, fixture.env, fixture.repo, "rev-parse", "main"))
	scratch := filepath.Join(fixture.home, "scratch", fixture.project.Name, "t2")
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		t.Fatal(err)
	}
	scratchWorktree := filepath.Join(scratch, "nested-worktree")
	gitTest(t, fixture.env, task.WorktreePath, "worktree", "add", "--detach", scratchWorktree, mainSHA)
	messageID, err := fixture.db.QueueMessage(ctx, task.ID, "stuck submission", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.ExecContext(ctx, `UPDATE messages SET status='submitting',claim_token='stuck',claimed_at=1 WHERE id=?`, messageID); err != nil {
		t.Fatal(err)
	}
	endReviewIdentityTask(t, fixture, "t2", "failed")
	if code, output := runReviewIdentityCLI(t, fixture, "teardown", "t2"); code != 0 {
		t.Fatalf("teardown Task with private resources: code=%d %s", code, output)
	}
	if _, err := os.Stat(scratch); !os.IsNotExist(err) {
		t.Errorf("Task scratch remains: %v", err)
	}
	if _, err := exec.Command("git", "-C", fixture.repo, "show-ref", "--verify", "refs/heads/"+task.Branch).CombinedOutput(); err == nil {
		t.Error("Review branch remains after Teardown")
	}
	worktrees := gitTest(t, fixture.env, filepath.Join(fixture.home, "mirrors", fixture.project.Name, fixture.project.Name+".git"), "worktree", "list", "--porcelain")
	if strings.Contains(worktrees, filepath.Clean(scratchWorktree)) || strings.Contains(worktrees, "prunable") {
		t.Errorf("scratch worktree registration remains: %s", worktrees)
	}
	message, err := fixture.db.MessageByID(ctx, messageID)
	if err != nil || message.Status != "abandoned_at_teardown" {
		t.Errorf("submitting message status=%q err=%v", message.Status, err)
	}
}

func TestFailedChangeTaskTeardownStillRequiresDiscard(t *testing.T) {
	t.Parallel()
	fixture := reviewIdentityFixture(t)
	if code, output := startReviewIdentityTask(t, fixture, "Failing author", "author", ""); code != 0 {
		t.Fatalf("start author Task: %s", output)
	}
	endReviewIdentityTask(t, fixture, "t1", "failed")
	if code, output := runReviewIdentityCLI(t, fixture, "teardown", "t1"); code == 0 || !strings.Contains(output, "teardown_refused") {
		t.Fatalf("teardown of failed Change Task without --discard: code=%d %s", code, output)
	}
	task, err := fixture.db.Task(context.Background(), fixture.project.ID, "t1")
	if err != nil || legacyState(task) != "failed" {
		t.Fatalf("failed Change Task state after refused teardown = %q, %v", task.State, err)
	}
}
