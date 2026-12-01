//go:build e2e

package e2e

import (
	"context"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/store"
)

// startQuickLoopChange admits a PR Change Task with an enabled Review Loop.
func startQuickLoopChange(t *testing.T, f *prLifecycleFixture, autoStart string) store.Task {
	t.Helper()
	stopBackgroundWatch(t, f)
	setFixtureDelivery(t, f.binary, f.repo, f.env, "pr", "shop")
	for _, setting := range [][2]string{{"review_loop.enabled", "true"}, {"review_loop.auto_start", autoStart}} {
		runPosse(t, f.binary, f.repo, f.env, "config", "set", setting[0], setting[1], "--project", "shop")
	}
	runPosse(t, f.binary, f.repo, f.env, "config", "set", "autonomy.yolo", "true", "--project", "shop")
	if code, output := startReviewIdentityTask(t, f, "Quick loop candidate", "author", ""); code != 0 {
		t.Fatalf("start Change Task: %d %s", code, output)
	}
	change := f.mustTask(t, "t1")
	commitFile(t, f, change, "candidate.txt", "candidate change")
	gitTest(t, f.env, change.WorktreePath, "push", "origin", change.Branch)
	signalReviewPolicyTask(t, f, change, "--pr", "https://github.com/acme/shop/pull/17")
	return f.mustTask(t, "t1")
}

func resubmitChange(t *testing.T, f *prLifecycleFixture, change store.Task, note string, doneArgs ...string) {
	t.Helper()
	env := setEnv(f.env, "HERDR_PANE_ID", change.PaneID)
	env = setEnv(env, "POSSE_WORKER_HOME", f.home)
	if code, output := runReleaseCLI(t, f.binary, change.WorktreePath, env, "signal", "working", note); code != 0 {
		t.Fatalf("reopen Change Task: %d %s", code, output)
	}
	turn, err := f.db.TaskTurnToken(context.Background(), change.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(doneArgs) == 0 {
		gitTest(t, f.env, change.WorktreePath, "push", "origin", change.Branch)
		doneArgs = []string{"--pr", "https://github.com/acme/shop/pull/17"}
	}
	if code, output := runReleaseCLI(t, f.binary, change.WorktreePath, env, append([]string{"signal", "done", note, "--turn", turn}, doneArgs...)...); code != 0 {
		t.Fatalf("complete follow-up: %d %s", code, output)
	}
}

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

// advanceTarget commits one file on the frozen target and pushes it to origin.
