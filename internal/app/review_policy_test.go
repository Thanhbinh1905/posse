package app

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/taskplan"
)

func resolveLegacyReviewPlan(t *testing.T, request taskplan.Request, review string) taskplan.Plan {
	t.Helper()
	plan, err := taskplan.Resolve(request)
	if err != nil {
		t.Fatal(err)
	}
	plan.Review = review
	return plan
}

func freezeReviewPolicy(t *testing.T, f *reviewVerdictFixture, policy string, version int) {
	t.Helper()
	plan := resolveLegacyReviewPlan(t, taskplan.Request{
		Brief:     taskplan.Select("brief", "change.md", []byte("---\ntype: change\ntitle: Candidate\ndone_when: checked\n---\n")),
		Execution: taskplan.Execution{Scope: "repo", Base: "main", Target: "main"},
		Launch:    taskplan.Launch{ProfileName: "author", Profile: config.Profile{Kind: "claude"}},
		Delivery:  "local", Autonomy: config.Autonomy{Review: "lead", Merge: "auto"},
		Paths: taskplan.Paths{Scratch: filepath.Join(f.home, "scratch", "shop", "t1"), Output: filepath.Join(f.home, "projects", "shop", "tasks", "t1")},
	}, policy)
	plan.Version = version
	plan.Preferences = append(plan.Preferences, taskplan.Preference{Name: "review", Value: policy, Source: "defaults.review"})
	data, err := plan.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(context.Background(), `UPDATE tasks SET plan_json=? WHERE id=?`, data, f.task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(context.Background(), `INSERT INTO task_plan_revisions(task_id,revision,plan_json) VALUES(?,1,?)`, f.task.ID, data); err != nil {
		t.Fatal(err)
	}
	f.task.PlanJSON = data
}
