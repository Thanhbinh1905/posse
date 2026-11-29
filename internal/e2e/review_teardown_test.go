//go:build e2e

package e2e

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/store"
)

func endReviewIdentityTask(t *testing.T, fixture *prLifecycleFixture, taskID, state string) {
	t.Helper()
	if _, err := fixture.db.ExecContext(context.Background(), `UPDATE tasks SET state=? WHERE seq=? AND state='working'`, state, strings.TrimPrefix(taskID, "t")); err != nil {
		t.Fatal(err)
	}
}

func TestEndedReviewTaskTeardownPreservesFindingsAndReport(t *testing.T) {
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
			if err != nil || string(task.State) != "torn-down" {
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

func TestTeardownReclaimsCandidatesScratchWorktreesReviewBranchAndSubmittingMessage(t *testing.T) {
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
	candidatePath := filepath.Join(fixture.home, "projects", fixture.project.Name, "tasks", "t2", "candidates", fixture.project.Name, "g1")
	if err := os.MkdirAll(filepath.Dir(candidatePath), 0o700); err != nil {
		t.Fatal(err)
	}
	gitTest(t, fixture.env, fixture.repo, "worktree", "add", "--detach", candidatePath, mainSHA)
	if err := os.WriteFile(filepath.Join(candidatePath, "candidate.txt"), []byte("unmerged candidate\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, fixture.env, candidatePath, "add", "candidate.txt")
	gitTest(t, fixture.env, candidatePath, "-c", "user.name=Worker", "-c", "user.email=worker@example.com", "commit", "-m", "candidate")
	candidateSHA := strings.TrimSpace(gitTest(t, fixture.env, candidatePath, "rev-parse", "HEAD"))
	gitTest(t, fixture.env, fixture.repo, "branch", "candidate-base", candidateSHA)
	if _, err := fixture.db.ExecContext(ctx, `UPDATE tasks SET base_ref='candidate-base' WHERE id=?`, task.ID); err != nil {
		t.Fatal(err)
	}
	candidateRef := "refs/posse/candidate/t2"
	gitTest(t, fixture.env, fixture.repo, "update-ref", candidateRef, candidateSHA)
	if _, err := fixture.db.CreateValidationCandidate(ctx, store.ValidationCandidate{
		TaskID: task.ID, Repo: fixture.project.Name, SubmittedSHA: candidateSHA, CandidateSHA: candidateSHA,
		TargetSHA: mainSHA, ExpectedRemoteSHA: mainSHA, RefName: candidateRef, WorktreePath: candidatePath,
		Summary: "Private candidate",
	}); err != nil {
		t.Fatal(err)
	}
	orphanScratch := filepath.Join(fixture.home, "scratch", fixture.project.Name, "t999")
	if err := os.MkdirAll(orphanScratch, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(orphanScratch, "leftover"), []byte("cleanup plan"), 0o600); err != nil {
		t.Fatal(err)
	}
	pruneCode, prunePlan := runReviewIdentityCLI(t, fixture, "pool", "prune")
	if pruneCode != 0 || !strings.Contains(prunePlan, "safety_predicate") || !strings.Contains(prunePlan, "owner") {
		t.Fatalf("pool prune dry run omitted typed reclaimer fields: %s", prunePlan)
	}
	doctorCode, doctorPlan := runReviewIdentityCLI(t, fixture, "doctor")
	if doctorCode != 0 || !strings.Contains(doctorPlan, "reclaimer_plan") {
		t.Fatalf("doctor omitted the Reclaimer plan: %s", doctorPlan)
	}
	scratch := filepath.Join(fixture.home, "scratch", fixture.project.Name, "t2")
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		t.Fatal(err)
	}
	scratchWorktree := filepath.Join(scratch, "nested-worktree")
	gitTest(t, fixture.env, fixture.repo, "worktree", "add", "--detach", scratchWorktree, mainSHA)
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
	if _, err := os.Stat(candidatePath); !os.IsNotExist(err) {
		t.Errorf("candidate worktree remains: %v", err)
	}
	if _, err := os.Stat(scratch); !os.IsNotExist(err) {
		t.Errorf("Task scratch remains: %v", err)
	}
	if ref := gitTest(t, fixture.env, fixture.repo, "for-each-ref", "--format=%(refname)", "refs/posse/candidate/t2"); strings.TrimSpace(ref) != "" {
		t.Errorf("candidate ref remains: %s", ref)
	}
	if _, err := exec.Command("git", "-C", fixture.repo, "show-ref", "--verify", "refs/heads/"+task.Branch).CombinedOutput(); err == nil {
		t.Error("Review branch remains after Teardown")
	}
	worktrees := gitTest(t, fixture.env, fixture.repo, "worktree", "list", "--porcelain")
	if strings.Contains(worktrees, filepath.Clean(scratchWorktree)) || strings.Contains(worktrees, "prunable") {
		t.Errorf("scratch worktree registration remains: %s", worktrees)
	}
	message, err := fixture.db.MessageByID(ctx, messageID)
	if err != nil || message.Status != "abandoned_at_teardown" {
		t.Errorf("submitting message status=%q err=%v", message.Status, err)
	}
	var applied int
	if err := fixture.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM reclaimer_applied_items WHERE task_id=?`, task.ID).Scan(&applied); err != nil || applied < 4 {
		t.Errorf("recorded Reclaimer applied rows=%d err=%v; want candidate, scratch, branch, and message rows", applied, err)
	}
	bundles, err := filepath.Glob(filepath.Join(fixture.home, "projects", fixture.project.Name, "tasks", "t2", "discard", "*.bundle"))
	if err != nil || len(bundles) == 0 {
		t.Fatalf("unreached candidate tip has no bundle: %v %v", bundles, err)
	}
	if _, err := exec.Command("git", "-C", fixture.repo, "bundle", "verify", bundles[0]).CombinedOutput(); err != nil {
		t.Fatalf("verify saved candidate bundle %s: %v", bundles[0], err)
	}
	heads, err := exec.Command("git", "-C", fixture.repo, "bundle", "list-heads", bundles[0]).Output()
	if err != nil || !strings.Contains(string(heads), candidateSHA) {
		t.Fatalf("bundle heads=%q err=%v; want removed candidate tip %s", heads, err, candidateSHA)
	}
}

func TestFailedChangeTaskTeardownStillRequiresDiscard(t *testing.T) {
	fixture := reviewIdentityFixture(t)
	if code, output := startReviewIdentityTask(t, fixture, "Failing author", "author", ""); code != 0 {
		t.Fatalf("start author Task: %s", output)
	}
	endReviewIdentityTask(t, fixture, "t1", "failed")
	if code, output := runReviewIdentityCLI(t, fixture, "teardown", "t1"); code == 0 || !strings.Contains(output, "teardown_refused") {
		t.Fatalf("teardown of failed Change Task without --discard: code=%d %s", code, output)
	}
	task, err := fixture.db.Task(context.Background(), fixture.project.ID, "t1")
	if err != nil || string(task.State) != "failed" {
		t.Fatalf("failed Change Task state after refused teardown = %q, %v", task.State, err)
	}
}
