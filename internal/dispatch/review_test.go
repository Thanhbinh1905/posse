package dispatch

import (
	"strings"
	"testing"
)

func TestBriefDeliverySelectsUnifiedDeliveryAndAcceptsLegacyFields(t *testing.T) {
	for _, delivery := range []string{"greenhouse", "pr", "local"} {
		text := "---\ntype: change\ntitle: Delivery\ndone_when: checked\ndelivery: " + delivery + "\n---\n"
		brief, err := ParseBriefText(text)
		if err != nil || brief.Delivery != delivery {
			t.Fatalf("delivery %s refused: %#v %v", delivery, brief, err)
		}
	}
	for field, want := range map[string]string{"merge_mode: pr": "pr", "review: full-pipeline": "greenhouse", "review_provider: greenhouse": ""} {
		text := "---\ntype: change\ntitle: Legacy setting\ndone_when: checked\n" + field + "\n---\n"
		brief, err := ParseBriefText(text)
		if err != nil || brief.Delivery != want {
			t.Fatalf("legacy field %q = %#v, %v; want delivery %q", field, brief, err, want)
		}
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

func TestReviewPolicyTighteningAndScopedChoice(t *testing.T) {
	for _, tc := range []struct {
		current, requested string
		consent, allowed   bool
	}{
		{"none", "", false, true}, {"none", "quick", false, true}, {"quick", "full-pipeline", false, true},
		{"quick", "none", false, false}, {"full-pipeline", "quick", false, false},
		{"quick", "none", true, true}, {"full-pipeline", "quick", true, true},
		{"no-mistakes", "quick", true, false}, {"full-pipeline", "no-mistakes", true, false},
		{"always", "none", true, false}, {"local", "quick", true, false},
		{"none", "local", false, false}, {"none", "local", true, false}, {"none", "invented", true, false},
	} {
		got, err := ResolveReview(tc.requested, tc.current, tc.consent)
		if (err == nil) != tc.allowed {
			t.Errorf("%+v: %q %v", tc, got, err)
		}
	}
}
