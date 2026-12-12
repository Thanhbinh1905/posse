package app

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/store"
	"github.com/thanhbinh1905/posse/internal/taskplan"
)

func installFullPipelinePlan(t *testing.T, fixture *prMergeFixture, workflowOptIn ...bool) {
	t.Helper()
	runWorkflows := len(workflowOptIn) > 0 && workflowOptIn[0]
	plan := resolveLegacyReviewPlan(t, taskplan.Request{
		Brief:     taskplan.Select("brief", "change.md", []byte("---\ntype: change\ntitle: Candidate\ndone_when: candidate is promoted\n---\nImplement the requested change.\n")),
		Execution: taskplan.Execution{Scope: "repo", Base: "main", Target: "main"},
		Launch:    taskplan.Launch{ProfileName: "author", Profile: config.Profile{Kind: "claude"}},
		Delivery:  "pr", Autonomy: config.Autonomy{Review: "ask", Merge: "ask"},
		Paths: taskplan.Paths{Scratch: filepath.Join(fixture.home, "scratch", "shop", "t1"), Output: filepath.Join(fixture.home, "projects", "shop", "tasks", "t1")},
	}, "full-pipeline")
	plan.WorkflowJobs = runWorkflows
	plan.Preferences = append(plan.Preferences, taskplan.Preference{Name: "review", Value: "full-pipeline", Source: "defaults.review"})
	encoded, err := plan.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.ExecContext(context.Background(), `UPDATE tasks SET plan_json=? WHERE id=?`, encoded, fixture.task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.ExecContext(context.Background(), `INSERT INTO task_plan_revisions(task_id,revision,plan_json) VALUES(?,1,?)`, fixture.task.ID, encoded); err != nil {
		t.Fatal(err)
	}
	fixture.task, err = fixture.db.Task(context.Background(), fixture.project.ID, "t1")
	if err != nil {
		t.Fatal(err)
	}
}

func recordCandidateReviewPass(t *testing.T, fixture *prMergeFixture, candidateHead string) {
	t.Helper()
	ctx := context.Background()
	if _, err := fixture.db.NextTaskLaunchWithIdentity(ctx, fixture.task.ID, "author", "model-a", true); err != nil {
		t.Fatal(err)
	}
	var err error
	fixture.task, err = fixture.db.TaskByID(ctx, fixture.project.ID, fixture.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	reviewID, err := fixture.db.CreateTask(ctx, fixture.project.ID, store.Task{
		Seq: 2, Type: "review", ReviewsTaskID: fixture.task.ID, Title: "Independent candidate review", State: store.StateSpawning,
		MergeMode: "local", ReviewTargets: []store.ReviewTarget{{Repository: fixture.project.Name, Commit: candidateHead}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.NextTaskLaunchWithIdentity(ctx, reviewID, "reviewer", "model-b", true); err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.Transition(ctx, reviewID, store.StateSpawning, store.StateWorking, "cli", "started"); err != nil {
		t.Fatal(err)
	}
	review, err := fixture.db.TaskByID(ctx, fixture.project.ID, reviewID)
	if err != nil {
		t.Fatal(err)
	}
	if state, err := fixture.db.RecordWorkerSignalWithVerdict(ctx, review, "done", "Review passed", map[string]string{}, "task_done", &store.ReviewVerdictInput{
		Verdict: store.ReviewPass, ReportSHA256: strings.Repeat("a", 64),
	}); err != nil || state != store.StateReported {
		t.Fatalf("record independent candidate Review: state=%s err=%v", state, err)
	}
}

func TestCIFixInstructionNamesRunJobAndLogCommand(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", store.StateWorking)
	observation := store.PRObservation{HeadSHA: fixture.headSHA}
	check := failedCheck{Name: "unit", URL: "https://github.com/acme/app/actions/runs/11/job/22", RunID: "11", JobID: "22"}
	ci := renderCIFixInstruction(fixture.task, nil, observation, repositoryForge{Kind: "github"}, "https://github.com/acme/app/pull/1", "", []failedCheck{check}, map[string]string{"unit": "failed"})
	for _, required := range []string{"Run: 11", "Job: 22", "`gh run view --job 22 --log-failed --repo acme/app`"} {
		if !strings.Contains(ci, required) {
			t.Errorf("CI fix instruction omitted %q: %s", required, ci)
		}
	}
}
