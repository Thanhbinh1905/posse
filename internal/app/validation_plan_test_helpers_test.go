package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/store"
)

func installValidationPlanForReview(t *testing.T, fixture *prMergeFixture, review string) {
	t.Helper()
	ctx := context.Background()
	briefPath := filepath.Join(fixture.home, "projects", "shop", "tasks", "t1", "brief.md")
	briefData, err := os.ReadFile(briefPath)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := store.Resolve(store.Request{
		Brief:         store.Select("brief", briefPath, briefData),
		Execution:     store.Execution{Mode: "sandbox", Scope: "repo", Base: "main", Target: "main"},
		Launch:        store.Launch{ProfileName: "claude", Profile: config.Profile{Kind: "claude"}},
		Delivery:      fixture.task.MergeMode,
		Autonomy:      config.Autonomy{Review: "ask", Merge: "ask"},
		ConfigSources: []string{"test"},
		Paths: store.Paths{
			Scratch: filepath.Join(fixture.home, "scratch", "shop", "{task}"),
			Output:  filepath.Join(fixture.home, "projects", "shop", "tasks", "{task}"),
		},
		ValidationLoops: &store.ValidationLoops{
			Review: store.ReviewLoop{Enabled: true, MaxRounds: 3, BlockAt: "P1", AutoStart: true},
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
}
