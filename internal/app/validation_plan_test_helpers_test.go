package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/taskplan"
)

func installValidationPlanForReview(t *testing.T, fixture *prMergeFixture, review string) {
	t.Helper()
	ctx := context.Background()
	briefPath := filepath.Join(fixture.home, "projects", "shop", "tasks", "t1", "brief.md")
	briefData, err := os.ReadFile(briefPath)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := taskplan.Resolve(taskplan.Request{
		Brief:         taskplan.Select("brief", briefPath, briefData),
		Execution:     taskplan.Execution{Mode: "sandbox", Scope: "repo", Base: "main", Target: "main"},
		Launch:        taskplan.Launch{ProfileName: "claude", Profile: config.Profile{Kind: "claude"}},
		Delivery:      fixture.task.MergeMode,
		Autonomy:      config.Autonomy{Review: "ask", Merge: "ask"},
		ConfigSources: []string{"test"},
		Paths: taskplan.Paths{
			Scratch: filepath.Join(fixture.home, "scratch", "shop", "{task}"),
			Output:  filepath.Join(fixture.home, "projects", "shop", "tasks", "{task}"),
		},
		ValidationLoops: &taskplan.ValidationLoops{
			Review: taskplan.ReviewLoop{Enabled: true, MaxRounds: 3, BlockAt: "P1", AutoStart: true},
			CI:     config.CILoop{MaxFixRounds: 3, RerunCancelled: 1},
		},
		MergeMethod: "squash",
	})
	if err != nil {
		t.Fatal(err)
	}
	plan.Review = review
	encoded, err := plan.Bind("t1").Encode()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.ExecContext(ctx, `UPDATE tasks SET plan_json=? WHERE id=?`, encoded, fixture.task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.ExecContext(ctx, `INSERT INTO task_plan_revisions(task_id,revision,plan_json) VALUES(?,1,?)`, fixture.task.ID, encoded); err != nil {
		t.Fatal(err)
	}
}
