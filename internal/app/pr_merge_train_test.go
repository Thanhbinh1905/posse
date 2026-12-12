package app

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/store"
)

func TestPRWatchRetainsGreenObservationForQueuedFullPipelineFollower(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", store.StateDone)
	ctx := context.Background()
	installValidationPlanForReview(t, fixture, "full-pipeline")
	first, err := fixture.db.Task(ctx, fixture.project.ID, "t1")
	if err != nil {
		t.Fatal(err)
	}
	firstURL := "https://github.com/acme/shop/pull/17"
	if err := fixture.db.Transition(ctx, first.ID, store.StateDone, store.StateMerging, "cli", "PR opened"); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.ExecContext(ctx, `UPDATE tasks SET pr_url=?,gated_sha=? WHERE id=?`, firstURL, fixture.headSHA, first.ID); err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.EnterMergeQueue(ctx, first.ID, "", "main", time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	secondID, err := fixture.db.CreateTask(ctx, fixture.project.ID, store.Task{Seq: 2, Type: "change", Title: "Second full-pipeline PR", State: store.StateSpawning, MergeMode: "pr", Branch: "posse/t2", BaseRef: "main", AutonomyMerge: "ask"})
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		from, to store.State
		source   string
	}{{store.StateSpawning, store.StateWorking, "cli"}, {store.StateWorking, store.StateDone, "worker"}, {store.StateDone, store.StateMerging, "cli"}} {
		if step.to == store.StateDone {
			if _, err := fixture.db.AddSignal(ctx, secondID, "done", "second Worker completion", nil); err != nil {
				t.Fatal(err)
			}
		}
		if err := fixture.db.Transition(ctx, secondID, step.from, step.to, step.source, "second PR"); err != nil {
			t.Fatal(err)
		}
	}
	secondURL := "https://github.com/acme/shop/pull/18"
	if _, err := fixture.db.ExecContext(ctx, `UPDATE tasks SET pr_url=?,gated_sha=?,plan_json=? WHERE id=?`, secondURL, fixture.headSHA, first.PlanJSON, secondID); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.ExecContext(ctx, `INSERT INTO task_plan_revisions(task_id,revision,plan_json) VALUES(?,1,?)`, secondID, first.PlanJSON); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.ExecContext(ctx, `INSERT INTO pr_observations(project_id,task_id,pr_url,head_sha,state,checks,review,mergeable,observed_at,confirmed_at) VALUES(?,?,?,?,?,?,?,?,?,?)`, fixture.project.ID, secondID, secondURL, fixture.headSHA, "OPEN", `{"state":"SUCCESS"}`, "APPROVED", "MERGEABLE", time.Now().UnixMilli(), time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	fixture.advanceTarget(t, false, true)
	response := map[string]any{"data": map[string]any{"repo1": map[string]any{
		"pr1": stackedWatchPull(firstURL, "OPEN", fixture.headSHA, "main", ""),
		"pr2": stackedWatchPull(secondURL, "OPEN", fixture.headSHA, "main", ""),
	}}}
	data, err := json.Marshal(response)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fixture.ghState, data, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(fixture.home, fixture.project.Name)
	if err != nil {
		t.Fatal(err)
	}
	if err := fixture.service.pollProjectPullRequests(ctx, fixture.db, fixture.project, cfg, true); err != nil {
		t.Fatal(err)
	}
	observation, err := fixture.db.LatestPRObservation(ctx, secondID)
	if err != nil || decodeChecks(observation.Checks).State != "SUCCESS" {
		t.Fatalf("queued follower observation = %#v, err=%v; want retained green checks", observation, err)
	}
}
