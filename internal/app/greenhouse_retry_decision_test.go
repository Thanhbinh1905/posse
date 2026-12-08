package app

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/thanhbinh1905/posse/internal/store"
)

func TestApplyGreenhouseRetryDecisionStartsSameHeadReview(t *testing.T) {
	f := newPRMergeFixture(t, "local", store.StateDone)
	defer f.db.Close()
	ctx := context.Background()
	attachPRFixtureSandbox(t, f)
	if err := f.db.SetProjectLead(ctx, f.project.ID, "fixture", "lead-pane", "lead"); err != nil {
		t.Fatal(err)
	}
	installValidationPlanForReview(t, f, "full-pipeline")
	var err error
	f.task, err = f.db.TaskByID(ctx, f.project.ID, f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := f.task.AdmittedPlan()
	if err != nil {
		t.Fatal(err)
	}
	plan.ReviewProvider = store.GreenhouseReviewProvider
	encoded, err := plan.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE tasks SET plan_json=? WHERE id=?`, encoded, f.task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `INSERT OR REPLACE INTO task_plan_revisions(task_id,revision,plan_json) VALUES(?,1,?)`, f.task.ID, encoded); err != nil {
		t.Fatal(err)
	}
	f.task, err = f.db.TaskByID(ctx, f.project.ID, f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.home, "config.toml"), []byte("review_provider = \"greenhouse\"\n[defaults]\nmerge_mode = \"pr\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for attempt := range greenhouseReviewFailureLimit {
		at := int64(100 + attempt*10)
		if err := f.db.RecordGreenhouseReviewRequest(ctx, store.GreenhouseReviewRequest{ProjectID: f.project.ID, TaskID: f.task.ID, Repository: f.project.Name, RequestedHead: f.headSHA, Provider: store.GreenhouseReviewProvider, RequestedAt: 90, SettledAt: at, Outcome: "failed"}); err != nil {
			t.Fatal(err)
		}
	}
	noticeID, err := f.db.CreateGreenhouseNeedsDecisionNoticeOnce(ctx, f.project.ID, f.task.ID, f.project.Name, f.headSHA, "pi is not installed on PATH")
	if err != nil || !noticeID {
		t.Fatalf("create retry Notice: created=%t err=%v", noticeID, err)
	}
	notices, err := f.db.Notices(ctx, f.project.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	var id int64
	for _, notice := range notices {
		if notice.Kind == "needs_decision" {
			id = notice.ID
		}
	}
	if id == 0 {
		t.Fatal("retry Notice not found")
	}
	if err := f.service.raiseNoticeDecisions(ctx, f.db, f.project); err != nil {
		t.Fatal(err)
	}
	decisions, err := f.db.Decisions(ctx, f.project.ID, true)
	if err != nil || len(decisions) != 1 {
		t.Fatalf("retry Decisions = %+v, %v", decisions, err)
	}
	decision := decisions[0]
	decision, err = f.db.AnswerDecision(ctx, f.project.ID, decision.ID, "retry", "Retry after repairing the review environment")
	if err != nil {
		t.Fatal(err)
	}
	starts := 0
	previous := selfExecCommand
	selfExecCommand = func(...string) (*exec.Cmd, error) {
		starts++
		return exec.Command("true"), nil
	}
	t.Cleanup(func() { selfExecCommand = previous })
	if code, output, stderr := f.run("apply", fmt.Sprint(decision.ID)); code != 0 {
		t.Fatalf("apply retry Decision: %s %s", output, stderr)
	}
	if starts != 1 {
		t.Fatalf("same-head retry starts=%d, want one review", starts)
	}
}
