//go:build e2e

package e2e

import (
	"strings"
	"testing"
)

func TestBlockingReviewFindingRefusesMergeUnderReviewNone(t *testing.T) {
	f := reviewIdentityFixture(t)
	stopBackgroundWatch(t, f)
	runPosse(t, f.binary, f.repo, f.env, "config", "set", "review_loop.enabled", "true")
	runPosse(t, f.binary, f.repo, f.env, "config", "set", "autonomy.yolo", "true", "--project", "shop")
	if code, output := startReviewIdentityTask(t, f, "Unreviewed policy", "author", ""); code != 0 {
		t.Fatalf("start Change Task: %d %s", code, output)
	}
	change := f.mustTask(t, "t1")
	commitFile(t, f, change, "review-issue.txt", "unsafe operation")
	signalReviewPolicyTask(t, f, change)
	if plan, err := change.AdmittedPlan(); err != nil || plan == nil || plan.Review != "none" {
		t.Fatalf("Change Task was not admitted with review none: %#v %v", plan, err)
	}
	recordBlockingReviewFinding(t, f, "t1")
	before := gitTest(t, f.env, f.repo, "rev-parse", "main")
	for _, args := range [][]string{{"merge", "t1"}, {"merge", "t1", "--execute"}} {
		if code, output := runReviewIdentityCLI(t, f, args...); code != 1 || !strings.Contains(output, `"review_findings_open"`) {
			t.Fatalf("posse %s ignored a blocking finding under review none: %d %s", strings.Join(args, " "), code, output)
		}
	}
	if got := gitTest(t, f.env, f.repo, "rev-parse", "main"); got != before {
		t.Fatal("refused Merge changed main")
	}
	const quote = "Accept the unsafe operation finding for this Task."
	if code, output := runReviewIdentityCLI(t, f, "review", "dispose", "t1", "P-1", "accept", "--user-approved", quote); code != 0 {
		t.Fatalf("record User acceptance: %d %s", code, output)
	}
	if code, output := runReviewIdentityCLIWithResourceConflictRetry(t, f, "merge", "t1", "--execute", "--user-approved", "Merge this accepted Task"); code != 0 {
		t.Fatalf("User-accepted finding still refused Merge: %d %s", code, output)
	}
	if got := strings.TrimSpace(gitTest(t, f.env, f.repo, "rev-parse", "main")); got != strings.TrimSpace(gitTest(t, f.env, change.WorktreePath, "rev-parse", "HEAD")) {
		t.Fatal("accepted Task did not land")
	}
}
