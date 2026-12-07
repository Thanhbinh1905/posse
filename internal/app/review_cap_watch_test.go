package app

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/store"
)

func TestWatchMaintenanceHandlesReviewCapWithoutPendingDecision(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", store.StateDone)
	defer fixture.db.Close()
	ctx := context.Background()
	freezeCILoopWithReview(t, fixture, 0, 0, "full-pipeline")
	plan, err := fixture.task.AdmittedPlan()
	if err != nil {
		t.Fatal(err)
	}
	plan.ReviewProvider = store.GreenhouseReviewProvider
	encoded, err := plan.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.ExecContext(ctx, `UPDATE tasks SET plan_json=? WHERE id=?`, encoded, fixture.task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.ExecContext(ctx, `UPDATE task_plan_revisions SET plan_json=? WHERE task_id=?`, encoded, fixture.task.ID); err != nil {
		t.Fatal(err)
	}
	fixture.task, err = fixture.db.TaskByID(ctx, fixture.project.ID, fixture.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	seedHistoricalValidationFixRounds(t, fixture, 3)
	if _, err := fixture.db.AddSignal(ctx, fixture.task.ID, "done", "Review completed", map[string]string{"greenhouse_pending_head": fixture.headSHA}); err != nil {
		t.Fatal(err)
	}
	verdict := store.Verdict{
		TaskID: fixture.task.ID, Repository: fixture.project.Name, Provider: store.GreenhouseReviewProvider,
		Protocol: "2", Grant: "shop/t1/shop/r4", Head: fixture.headSHA, Target: fixture.headSHA,
		ReviewBase: fixture.headSHA, Outcome: "findings", Blocking: 1, FindingsPath: "findings.md", Mode: "gate",
		Findings: []store.ProviderFinding{{
			Key: "blocking", Severity: "P1", Origin: "correctness", Path: "main.go", Line: 1,
			Excerpt: "bad", Guidance: "fix", Head: fixture.headSHA,
		}},
	}
	if recorded, err := fixture.db.RecordGreenhouseVerdict(ctx, verdict, func(context.Context) (string, error) { return fixture.headSHA, nil }); err != nil || !recorded {
		t.Fatalf("record findings Verdict: recorded=%v err=%v", recorded, err)
	}
	binding, err := reviewCapHead(ctx, fixture.db, fixture.project, fixture.task)
	if err != nil {
		t.Fatal(err)
	}
	if err := fixture.service.raiseReviewCapNotice(ctx, fixture.db, fixture.project, fixture.task, binding, 3, 3); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.service.queueGreenhouseReviewFix(ctx, fixture.db, fixture.project, fixture.task); err != nil {
		t.Fatalf("Greenhouse review retry at the reached cap without a pending Decision: %v", err)
	}
	var capNotices int
	if err := fixture.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM notices WHERE task_id=? AND kind='review_cap_reached'`, fixture.task.ID).Scan(&capNotices); err != nil {
		t.Fatal(err)
	}
	if capNotices != 1 {
		t.Fatalf("Review cap Notices = %d after retry at the same capped head, want one", capNotices)
	}

	secondWorktree := filepath.Join(fixture.root, "sandbox-2")
	gitTest(t, fixture.repo, "worktree", "add", "-b", "posse/t2", secondWorktree, "main")
	if err := os.WriteFile(filepath.Join(secondWorktree, "second-change.txt"), []byte("review this\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, secondWorktree, "add", "second-change.txt")
	gitTest(t, secondWorktree, "commit", "-m", "second worker change")
	secondHead := gitTest(t, secondWorktree, "rev-parse", "HEAD")
	secondID, err := fixture.db.CreateTask(ctx, fixture.project.ID, store.Task{
		Seq: 2, Type: "change", Title: "Reviewable Task", State: store.StateSpawning,
		MergeMode: "pr", Branch: "posse/t2", BaseRef: "main", WorktreePath: secondWorktree,
		PlanJSON: encoded, AutonomyMerge: "ask",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.Transition(ctx, secondID, store.StateSpawning, store.StateWorking, "cli", "started"); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.AddSignal(ctx, secondID, "done", "Ready for review", map[string]string{"greenhouse_pending_head": strings.TrimSpace(secondHead)}); err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.Transition(ctx, secondID, store.StateWorking, store.StateDone, "worker", "Ready for review"); err != nil {
		t.Fatal(err)
	}
	starts := 0
	previousExec := selfExecCommand
	selfExecCommand = func(...string) (*exec.Cmd, error) {
		starts++
		return exec.Command("true"), nil
	}
	t.Cleanup(func() { selfExecCommand = previousExec })
	if err := fixture.service.reconcileGreenhousePrepublication(ctx, fixture.db, fixture.home, fixture.project); err != nil {
		t.Fatalf("reconcile capped and reviewable Tasks: %v", err)
	}
	ownerPath := parallelReviewOwnerPath(filepath.Join(fixture.home, "projects", fixture.project.Name, "tasks", "t2", "greenhouse"), fixture.project.Name)
	if starts != 1 {
		t.Fatalf("Greenhouse review child starts = %d, want one for the reviewable Task after the capped Task", starts)
	}
	if _, err := os.Stat(ownerPath); err != nil {
		t.Fatalf("reviewable Task dispatch owner missing: %v", err)
	}
	cappedOwnerPath := parallelReviewOwnerPath(filepath.Join(fixture.home, "projects", fixture.project.Name, "tasks", "t1", "greenhouse"), fixture.project.Name)
	if _, err := os.Stat(cappedOwnerPath); !os.IsNotExist(err) {
		t.Fatalf("capped Task has a Greenhouse review owner: %v", err)
	}

	maintenanceErr := fixture.service.maintainProjectWatch(ctx, fixture.db, fixture.project)
	if maintenanceErr != nil {
		recordWatchFailure(&axi.Context{Context: ctx, ErrOut: io.Discard}, fixture.db, fixture.project.ID, map[string]string{}, "maintenance", maintenanceErr)
	}
	notices, err := fixture.db.Notices(ctx, fixture.project.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if countNoticeKind(notices, "pr_watch_failing") != 0 {
		t.Fatalf("watch maintenance raised pr_watch_failing for a reached Review cap: %#v", notices)
	}
	if maintenanceErr != nil {
		t.Fatalf("watch maintenance returned error with a reached Review cap: %v", maintenanceErr)
	}
}
