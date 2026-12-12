//go:build e2e

package e2e

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

func signalReviewPolicyTask(t *testing.T, f *prLifecycleFixture, task store.Task, args ...string) string {
	t.Helper()
	code, output := signalReviewPolicyTaskAllowFailure(t, f, task, args...)
	if code != 0 {
		t.Fatalf("posse signal done: exit %d\n%s", code, output)
	}
	return output
}

func signalReviewPolicyTaskAllowFailure(t *testing.T, f *prLifecycleFixture, task store.Task, args ...string) (int, string) {
	t.Helper()
	env := setEnv(f.env, "HERDR_PANE_ID", task.PaneID)
	env = setEnv(env, "POSSE_WORKER_HOME", f.home)
	env = taskAuthorGenerationEnv(env)
	// Do not complete a turn before the fake has consumed its launch prompt.
	// A late prompt must not turn the completed pane back into a working pane.
	ready := filepath.Join(f.root, "review-working-"+task.PaneID)
	if !waitForCondition(10*time.Second, func() bool {
		_, err := os.Stat(ready)
		return err == nil
	}) {
		t.Fatalf("Review-policy fake did not consume the launch prompt for %s", task.PaneID)
	}
	command := exec.Command(f.binary, append([]string{"signal", "done", "Checked"}, args...)...)
	command.Dir, command.Env = task.WorktreePath, env
	output, err := command.CombinedOutput()
	code := 0
	if exit, ok := err.(*exec.ExitError); ok {
		code = exit.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	// The identity fixture reports working after its launch prompt and then waits
	// for input. Complete that fake turn too, so reconciliation does not correctly
	// interpret its permanently-working pane as resumed work.
	if _, err := herdr.NewWithEnv("herdr", f.env).Run(context.Background(), "pane", "report-agent", task.PaneID, "--source", "posse.fake", "--agent", "claude", "--state", "idle"); err != nil {
		t.Fatal(err)
	}
	return code, string(output)
}

func TestSelectedReviewPolicyNoneKeepsMergeAuthorityWithoutCommandGates(t *testing.T) {
	f := reviewIdentityFixture(t)
	stopBackgroundWatch(t, f)
	// No explicit review setting: the built-in policy is none.
	runPosse(t, f.binary, f.repo, f.env, "config", "set", "review_loop.enabled", "true")
	runPosse(t, f.binary, f.repo, f.env, "config", "set", "review_loop.max_rounds", "1")
	runPosse(t, f.binary, f.repo, f.env, "config", "set", "review_loop.auto_start", "true")
	if code, out := startReviewIdentityTask(t, f, "No independent review", "author", ""); code != 0 {
		t.Fatalf("start: %d %s", code, out)
	}
	change := f.mustTask(t, "t1")
	gitTest(t, f.env, change.WorktreePath, "commit", "--allow-empty", "-m", "candidate")
	signalReviewPolicyTask(t, f, change)
	db, err := store.Open(f.home)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(context.Background(), `UPDATE tasks SET pr_url=? WHERE id=?`, "https://github.com/acme/shop/pull/17", change.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if code, out := runReviewIdentityCLI(t, f, "show", "t1", "--json"); code != 0 || !strings.Contains(out, `"review":"none"`) {
		t.Fatalf("show did not reflect the admitted review:none policy: %d %s", code, out)
	}
	before := gitTest(t, f.env, f.repo, "rev-parse", "main")
	code, out := runReviewIdentityCLI(t, f, "merge", "t1", "--execute")
	if code != 1 || !strings.Contains(out, "merge_approval_required") {
		t.Fatalf("authority bypassed: %d %s", code, out)
	}
	code, out = runReviewIdentityCLI(t, f, "merge", "t1")
	if code != 0 {
		t.Fatalf("local merge readiness: %d %s", code, out)
	}
	if got := gitTest(t, f.env, f.repo, "rev-parse", "main"); got != before {
		t.Fatal("refusal changed target")
	}
	if code, out = runReviewIdentityCLIWithResourceConflictRetry(t, f, "merge", "t1", "--execute", "--user-approved", "Merge this checked Task"); code != 0 {
		t.Fatalf("none refused: %d %s", code, out)
	}
	db, err = store.Open(f.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rounds, err := db.ReviewRoundsFor(context.Background(), change.ID)
	if err != nil || len(rounds) != 0 {
		t.Fatalf("review policy none unexpectedly admitted auto-start Review Rounds: %#v, %v", rounds, err)
	}
}

func runReviewIdentityCLIWithResourceConflictRetry(t *testing.T, f *prLifecycleFixture, args ...string) (int, string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		code, output := runReviewIdentityCLI(t, f, args...)
		if code == 0 || !strings.Contains(output, `"resource_conflict"`) || !time.Now().Before(deadline) {
			return code, output
		}
		// Project sync owns the same root-path lease; retry its safe transient conflict.
		time.Sleep(100 * time.Millisecond)
	}
}
