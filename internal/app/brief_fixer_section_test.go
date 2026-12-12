package app

import (
	"testing"

	"github.com/thanhbinh1905/posse/internal/taskplan"
)

const briefWithIntent = "---\ntype: change\ntitle: T\ndone_when: done\n---\nLead assumption text.\n\n## Intent\nUser's words (verbatim): \"ship it\"\nGoal: ship the change.\nLead assumptions: smallest fix.\n\n## Notes\nLead notes.\n"
const briefWithoutIntent = "---\ntype: change\ntitle: T\ndone_when: done\n---\nLead assumption text.\n"

func briefPlan(brief string) *taskplan.Plan {
	return &taskplan.Plan{Inputs: []taskplan.Input{taskplan.Select("brief", "change.md", []byte(brief))}}
}

func TestBriefFixerSectionPrintsOnlyIntentBlock(t *testing.T) {
	label, text := briefFixerSection(briefPlan(briefWithIntent))
	if label != "Intent (User words verbatim; Goal and Lead assumptions are Lead text)" || text != "User's words (verbatim): \"ship it\"\nGoal: ship the change.\nLead assumptions: smallest fix." {
		t.Fatalf("label=%q text=%q", label, text)
	}
}

func TestBriefFixerSectionFallsBackToWholeBody(t *testing.T) {
	label, text := briefFixerSection(briefPlan(briefWithoutIntent))
	if label != "Change Brief (verbatim)" || text != "Lead assumption text." {
		t.Fatalf("label=%q text=%q", label, text)
	}
}
