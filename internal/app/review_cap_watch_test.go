package app

import (
	"context"
	"fmt"
	"io"
	"testing"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/store"
)

func TestWatchMaintenanceHandlesPendingReviewCapDecision(t *testing.T) {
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
	if err := fixture.service.raiseNoticeDecisions(ctx, fixture.db, fixture.project); err != nil {
		t.Fatal(err)
	}
	decisions, err := fixture.db.PendingDecisions(ctx, fixture.project.ID)
	if err != nil || len(decisions) != 1 {
		t.Fatalf("pending Review cap Decision = %#v, %v", decisions, err)
	}
	if _, err := fixture.db.AnswerDecision(ctx, fixture.project.ID, decisions[0].ID, "rethink", "Use a new approach"); err != nil {
		t.Fatal(err)
	}
	if code, output, errOutput := fixture.run("apply", fmt.Sprint(decisions[0].ID)); code != 0 {
		t.Fatalf("apply rethink to retained predecessor: code=%d output=%s stderr=%s", code, output, errOutput)
	}
	if _, err := fixture.service.queueGreenhouseReviewFix(ctx, fixture.db, fixture.project, fixture.task); err != nil {
		t.Fatalf("Greenhouse review retry at the retained predecessor's reached cap: %v", err)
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
		t.Fatalf("watch maintenance raised pr_watch_failing for pending Review cap Decision: %#v", notices)
	}
	if maintenanceErr != nil {
		t.Fatalf("watch maintenance returned error with pending Review cap Decision: %v", maintenanceErr)
	}
}
