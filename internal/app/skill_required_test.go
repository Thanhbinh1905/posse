package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/store"
	"github.com/thanhbinh1905/posse/internal/taskplan"
)

func installRoleSkills(t *testing.T, fixture *prMergeFixture, skills ...string) {
	t.Helper()
	plan, err := fixture.task.AdmittedPlan()
	if err != nil || plan == nil {
		t.Fatalf("admitted plan: %v", err)
	}
	for _, skill := range skills {
		plan.Inputs = append(plan.Inputs, taskplan.Select("skill", skill, []byte("---\nname: "+skill+"\n---\n")))
	}
	encoded, err := plan.Encode()
	if err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{`UPDATE tasks SET plan_json=? WHERE id=?`, `UPDATE task_plan_revisions SET plan_json=? WHERE task_id=?`} {
		if _, err := fixture.db.ExecContext(context.Background(), query, encoded, fixture.task.ID); err != nil {
			t.Fatal(err)
		}
	}
	fixture.task, err = fixture.db.Task(context.Background(), fixture.project.ID, "t1")
	if err != nil {
		t.Fatal(err)
	}
}

func skillHookMarkerPath(fixture *prMergeFixture) string {
	return filepath.Join(fixture.home, "projects", "shop", "tasks", "t1", skillUseMarker)
}

func TestNoChangeDoneDoesNotRequireDiffTriggeredRoleSkills(t *testing.T) {
	fixture := newPRMergeFixture(t, "local", store.StateWorking)
	installFullPipelinePlan(t, fixture)
	installRoleSkills(t, fixture, "posse-deslop", "posse-no-comments", "posse-technical-writing")
	if err := os.MkdirAll(filepath.Dir(skillHookMarkerPath(fixture)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(skillHookMarkerPath(fixture), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	err := requireRoleSkillsUsed(context.Background(), fixture.db, fixture.home, fixture.project, fixture.task, true)
	if err == nil || !strings.Contains(err.Error(), "posse-technical-writing") || strings.Contains(err.Error(), "posse-deslop") {
		t.Fatalf("no-change done skill gate error = %v, want only the always-enforced skill", err)
	}
}

func TestRoleSkillsUnusedFailureNamesEverySkill(t *testing.T) {
	failure := roleSkillsUnusedFailure([]string{"posse-deslop", "go-style"})
	if failure.Code != "role_skills_unused" || !strings.Contains(failure.Message, "`posse-deslop`") || !strings.Contains(failure.Message, "`go-style`") {
		t.Fatalf("failure = %+v", failure)
	}
}

func TestNoticeSummaryNamesRoleSkillsWithNoUses(t *testing.T) {
	if got := withUnusedRoleSkills("Task is ready to merge", nil); got != "Task is ready to merge" {
		t.Fatalf("summary without gaps = %q", got)
	}
	got := withUnusedRoleSkills("Task is ready to merge", []string{"posse-deslop", "posse-unslop"})
	if got != "Task is ready to merge; role skills with 0 recorded uses: `posse-deslop`, `posse-unslop`" {
		t.Fatalf("summary = %q", got)
	}
}
