//go:build e2e

package e2e

import (
	"strings"
	"testing"
)

func gitRef(t *testing.T, f *prLifecycleFixture, gitDir, ref string) string {
	t.Helper()
	return strings.TrimSpace(gitTest(t, f.env, gitDir, "rev-parse", "--verify", ref))
}

func TestLocalDeliveryFastForwardsOnMerge(t *testing.T) {
	f := reviewIdentityFixture(t)
	stopBackgroundWatch(t, f)
	setFixtureDelivery(t, f.binary, f.repo, f.env, "local", "shop")
	if code, output := startReviewIdentityTask(t, f, "Local delivery", "author", ""); code != 0 {
		t.Fatalf("start Change Task: %d %s", code, output)
	}
	change := f.mustTask(t, "t1")
	gitTest(t, f.env, change.WorktreePath, "commit", "--allow-empty", "-m", "local change")
	head := strings.TrimSpace(gitTest(t, f.env, change.WorktreePath, "rev-parse", "HEAD"))
	workerEnv := setEnv(f.env, "HERDR_PANE_ID", change.PaneID)
	workerEnv = setEnv(workerEnv, "POSSE_WORKER_HOME", f.home)
	if code, output := runReleaseCLI(t, f.binary, change.WorktreePath, workerEnv, "signal", "done", "Local change ready"); code != 0 {
		t.Fatalf("done Signal: %d %s", code, output)
	}
	if got := strings.TrimSpace(gitTest(t, f.env, f.repo, "rev-parse", "main")); got == head {
		t.Fatal("local delivery moved the target before Merge")
	}
	if code, output := runReleaseCLI(t, f.binary, f.repo, f.leadEnv, "merge", "t1", "--execute", "--user-approved", "Merge the local change"); code != 0 {
		t.Fatalf("Merge local delivery: %d %s", code, output)
	}
	if got := strings.TrimSpace(gitTest(t, f.env, f.repo, "rev-parse", "main")); got != head {
		t.Fatalf("target=%s after Merge, want Task head %s", got, head)
	}
	assertTaskBranchAbsentOnBareOrigin(t, f, change.Branch)
}
