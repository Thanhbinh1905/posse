package dispatch

import (
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/config"
)

func TestDeliveryBriefReplacesMergeModeAndReview(t *testing.T) {
	header := "---\ntype: change\ntitle: Delivery\ndone_when: checked\n"
	for _, mode := range []string{"greenhouse", "pr", "local"} {
		if brief, err := ParseBriefText(header + "delivery: " + mode + "\n---\n"); err != nil || brief.Delivery != mode {
			t.Fatalf("delivery %s: %#v %v", mode, brief, err)
		}
	}
	if _, err := ParseBriefText(header + "delivery: quick\n---\n"); err == nil || !strings.Contains(err.Error(), "must be greenhouse, pr or local") {
		t.Fatalf("invalid delivery accepted: %v", err)
	}
	for _, old := range []string{"merge_mode: pr", "review: quick", "landing_mode: local"} {
		if _, err := ParseBriefText(header + old + "\n---\n"); err == nil || !strings.Contains(err.Error(), "was removed; use delivery") {
			t.Fatalf("%s accepted in a new Brief: %v", old, err)
		}
	}
	stored := header + "merge_mode: no-mistakes\nreview: full-pipeline\n---\n"
	for _, parse := range []func(string) (Brief, error){ParseStoredBriefText, ParseHistoricalBriefText} {
		if brief, err := parse(stored); err != nil || brief.Delivery != "no-mistakes" || brief.Review != "full-pipeline" {
			t.Fatalf("stored Brief unreadable: %#v %v", brief, err)
		}
	}
	brief, err := ParseBriefText(header + "delivery: local\n---\n")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := ValidateTightening(brief, "pr", config.Autonomy{}); err == nil || !strings.Contains(err.Error(), "delivery: cannot loosen the Project delivery") {
		t.Fatalf("looser delivery accepted: %v", err)
	}
	if mode, _, err := ResolveDelivery(brief, "pr", config.Autonomy{}, true); err != nil || mode != "local" {
		t.Fatalf("User choice did not select local: %q %v", mode, err)
	}
}
