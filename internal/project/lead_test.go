package project

import (
	"strings"
	"testing"
)

func TestLeadInstructionsStayWithinWordBudget(t *testing.T) {
	for delivery := range wakes {
		text := LeadInstructions(Lead{Project: "shop", Identity: "name: Lead", Language: "Reply to the User in the language they write in.", Delivery: delivery})
		if words := len(strings.Fields(text)); words > 1000 {
			t.Errorf("%s Lead instructions have %d words, over 1,000", delivery, words)
		}
		if strings.Contains(text, "{{") {
			t.Errorf("%s Lead instructions keep a placeholder:\n%s", delivery, text)
		}
	}
}
