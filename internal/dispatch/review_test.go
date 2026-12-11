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

func TestBriefReviewRoundsAreChangeOnlyAndBounded(t *testing.T) {
	brief, err := ParseBriefText("---\ntype: change\ntitle: Limited review\ndone_when: checked\nreview_rounds: 2\n---\n")
	if err != nil || brief.ReviewRounds != 2 {
		t.Fatalf("review_rounds parse = %#v, %v", brief, err)
	}
	for _, testCase := range []struct {
		name string
		text string
	}{
		{"zero", "review_rounds: 0"},
		{"above hard cap", "review_rounds: 4"},
		{"non-integer", "review_rounds: two"},
		{"non-Change", "type: research\nreview_rounds: 2"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			body := "type: change\n"
			if strings.HasPrefix(testCase.text, "type:") {
				body = ""
			}
			if _, err := ParseBriefText("---\n" + body + "title: Test\ndone_when: checked\n" + testCase.text + "\n---\n"); err == nil {
				t.Fatalf("accepted %s", testCase.text)
			}
		})
	}
}

func TestSupersedesIsChangeOnlyAndRequiresTaskReference(t *testing.T) {
	brief, err := ParseBriefText("---\ntype: change\ntitle: Rethink\ndone_when: checked\nsupersedes: t12\n---\n")
	if err != nil || brief.Supersedes != "t12" {
		t.Fatalf("supersedes parse = %#v, %v", brief, err)
	}
	for _, text := range []string{
		"---\ntype: research\ntitle: Report\ndone_when: checked\nsupersedes: t12\n---\n",
		"---\ntype: change\ntitle: Invalid\ndone_when: checked\nsupersedes: 12\n---\n",
	} {
		if _, err := ParseBriefText(text); err == nil {
			t.Fatalf("accepted invalid supersedes Brief %q", text)
		}
	}
}

