package taskplan_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/taskplan"
)

func TestPlansRecordDeliveryWithoutReview(t *testing.T) {
	r := request("change")
	r.Delivery = "pr"
	r.Brief = taskplan.Select("brief", "choice.md", []byte("---\ntype: change\ntitle: Choice\ndone_when: checked\ndelivery: local\n---\n"))
	if _, err := taskplan.Resolve(r); err == nil || !strings.Contains(err.Error(), "cannot loosen the Project delivery") {
		t.Fatalf("unapproved lighter delivery admitted: %v", err)
	}
	r.UserChoice = &taskplan.UserChoice{Quote: "Merge this one locally.", Actor: "lead", Source: "start --user-approved"}
	plan, err := taskplan.Resolve(r)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Delivery != "local" || len(plan.Preferences) != 1 || plan.Preferences[0].Name != "delivery" || !strings.HasPrefix(plan.Preferences[0].Source, "User choice") || strings.Join(plan.UserChoice.Fields, ",") != "delivery" {
		t.Fatalf("delivery choice not recorded: %#v", plan)
	}
	encoded, err := plan.Encode()
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal([]byte(encoded), &fields); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"review", "review_provider"} {
		if _, found := fields[key]; found {
			t.Fatalf("new plan writes %s: %s", key, encoded)
		}
	}
}

func TestStoredReviewPlansStillDecode(t *testing.T) {
	r := request("change")
	r.UserChoice = &taskplan.UserChoice{Quote: "Use quick review.", Actor: "lead", Source: "start --user-approved"}
	r.Brief = taskplan.Select("brief", "choice.md", []byte("---\ntype: change\ntitle: Choice\ndone_when: checked\ndelivery: local\n---\n"))
	plan, err := taskplan.Resolve(r)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := plan.Encode()
	if err != nil {
		t.Fatal(err)
	}
	var stored map[string]any
	if err := json.Unmarshal([]byte(encoded), &stored); err != nil {
		t.Fatal(err)
	}
	brief := taskplan.Select("brief", "choice.md", []byte("---\ntype: change\ntitle: Choice\ndone_when: checked\nmerge_mode: local\nreview: quick\n---\n"))
	input := stored["inputs"].([]any)[0].(map[string]any)
	input["bytes"], input["sha256"] = brief.Bytes, brief.SHA256
	choice := stored["user_choice"].(map[string]any)
	choice["brief_sha256"], choice["fields"] = brief.SHA256, []string{"delivery", "review"}
	stored["version"], stored["review"], stored["review_provider"] = 11, "quick", "greenhouse"
	stored["preferences"] = append(stored["preferences"].([]any), map[string]any{"name": "review", "value": "quick", "source": "User choice: start --user-approved"})
	data, err := json.Marshal(stored)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := taskplan.Decode(string(data))
	if err != nil || decoded.Review != "quick" || decoded.FrozenReviewProvider() != "greenhouse" || decoded.Delivery != "local" {
		t.Fatalf("stored review plan unreadable: %#v %v", decoded, err)
	}
}
