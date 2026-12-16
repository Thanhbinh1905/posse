package app

import (
	"testing"
)

func TestNoticeSummaryNamesRoleSkillsWithNoUses(t *testing.T) {
	if got := withUnusedRoleSkills("Task is ready to merge", nil); got != "Task is ready to merge" {
		t.Fatalf("summary without gaps = %q", got)
	}
	got := withUnusedRoleSkills("Task is ready to merge", []string{"posse-deslop", "posse-unslop"})
	if got != "Task is ready to merge; role skills with 0 recorded uses: `posse-deslop`, `posse-unslop`" {
		t.Fatalf("summary = %q", got)
	}
}
