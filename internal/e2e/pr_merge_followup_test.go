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

func TestWatchRuntimeDiscoversAndTearsDownMergedPR(t *testing.T) {
	t.Parallel()
	f := newPRLifecycleFixture(t)
	defer f.db.Close()
	brief := filepath.Join(f.root, "watch-follow-up.md")
	if err := os.WriteFile(brief, []byte("---\ntype: change\ntitle: PR follow-up\ndone_when: committed change exists\n---\nMake a PR change.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.startAndComplete(t, brief, "t1")
	runPosse(t, f.binary, f.repo, f.leadEnv, "merge", "t1")
	candidate := f.mustTask(t, "t1")
	merge := f.mergeOnLocalOrigin(t, candidate, "t1")
	f.writeGraphQL(t, "pr1", "MERGED", "SUCCESS", "APPROVED", "MERGEABLE", merge, candidate.GatedSHA)
	// No Lead command drives this reconcile. The hidden Project Watch observes the merge.
	f.waitTaskState(t, "t1", store.StateTornDown)
	assertNoValidationFixRound(t, f, "t1", "gate")
	assertNoValidationFixRound(t, f, "t1", "freshness")
	f.requireNotice(t, "t1", "pr_merged")
}

func TestMergedPRHasExactlyOneVisibleTeardownReason(t *testing.T) {
	t.Parallel()
	f := newPRLifecycleFixture(t)
	defer f.db.Close()
	brief := filepath.Join(f.root, "unsafe-follow-up.md")
	if err := os.WriteFile(brief, []byte("---\ntype: change\ntitle: PR follow-up\ndone_when: committed change exists\n---\nMake a PR change.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.startAndComplete(t, brief, "t1")
	runPosse(t, f.binary, f.repo, f.leadEnv, "merge", "t1")
	candidate := f.mustTask(t, "t1")
	if err := os.WriteFile(filepath.Join(candidate.WorktreePath, "untracked.txt"), []byte("orphan"), 0o600); err != nil {
		t.Fatal(err)
	}
	merge := f.mergeOnLocalOrigin(t, candidate, "t1")
	f.writeGraphQL(t, "pr1", "MERGED", "SUCCESS", "APPROVED", "MERGEABLE", merge, candidate.GatedSHA)
	reasons := func() int {
		notices, err := f.db.Notices(context.Background(), f.project.ID, false)
		if err != nil {
			t.Fatal(err)
		}
		count := 0
		for _, n := range notices {
			if n.TaskID == candidate.ID && n.Kind == "posse_error" {
				count++
			}
		}
		return count
	}
	if !waitForCondition(60*time.Second, func() bool {
		runPosse(t, f.binary, f.repo, f.leadEnv, "show", "t1")
		return reasons() > 0
	}) {
		t.Fatalf("merged PR with untracked work raised no posse_error: %#v", f.mustTask(t, "t1"))
	}
	runPosse(t, f.binary, f.repo, f.leadEnv, "show", "t1")
	if got := reasons(); got != 1 {
		t.Fatalf("merged PR has %d visible close failure reasons, want one", got)
	}
	task := f.mustTask(t, "t1")
	if task.State != store.StateMerged || task.MergedRef != merge {
		t.Fatalf("merged PR with untracked work left merged state: %#v", task)
	}
	if content, err := os.ReadFile(filepath.Join(candidate.WorktreePath, "untracked.txt")); err != nil || string(content) != "orphan" {
		t.Fatalf("untracked work was lost: %q %v", content, err)
	}
	assertNoValidationFixRound(t, f, "t1", "gate")
	assertNoValidationFixRound(t, f, "t1", "freshness")
}

func assertNoValidationFixRound(t *testing.T, f *prLifecycleFixture, taskID, kind string) {
	t.Helper()
	task := f.mustTask(t, taskID)
	var count int
	if err := f.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM validation_fix_rounds WHERE ship_task_id=? AND kind=?`, task.ID, kind).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("merged PR queued %s fix rounds after merge: %d", kind, count)
	}
}

// Assert against Git's worktree registry, not only the checkout filesystem.
func assertSandboxUnlocked(t *testing.T, env []string, repo, path string) {
	t.Helper()
	listing := gitTest(t, env, repo, "worktree", "list", "--porcelain")
	for _, block := range strings.Split(listing, "\n\n") {
		if strings.HasPrefix(block, "worktree "+path+"\n") && strings.Contains("\n"+block+"\n", "\nlocked ") {
			t.Fatalf("released Sandbox %s is still locked: %s", path, block)
		}
	}
}

func TestMergeInterruptsFollowUpAndReleasesWorker(t *testing.T) {
	t.Parallel()
	f := newPRLifecycleFixture(t)
	defer f.db.Close()
	client := herdr.NewWithEnv("herdr", f.env)
	if !waitForCondition(10*time.Second, func() bool { return len(watchPIDs(f.root)) == 1 }) {
		t.Fatalf("hidden Project watch missing: %v", watchPIDs(f.root))
	}
	if panes := watchPanes(t, client); len(panes) != 0 {
		t.Fatalf("Project watch opened visible Watch panes: %#v", panes)
	}
	brief := filepath.Join(f.root, "follow-up.md")
	if err := os.WriteFile(brief, []byte("---\ntype: change\ntitle: PR follow-up\ndone_when: committed change exists\n---\nMake a PR change.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.startAndComplete(t, brief, "t1")
	runPosse(t, f.binary, f.repo, f.leadEnv, "merge", "t1")
	candidate := f.mustTask(t, "t1")
	f.writeGraphQL(t, "pr1", "OPEN", "PENDING", "REVIEW_REQUIRED", "MERGEABLE", "", candidate.GatedSHA)
	if err := os.WriteFile(filepath.Join(f.root, "pause-fix-commit"), []byte("wait"), 0o600); err != nil {
		t.Fatal(err)
	}
	runPosse(t, f.binary, f.repo, f.leadEnv, "send", "t1", "Handle the follow-up.")
	if got := f.mustTask(t, "t1"); got.State != store.StateWorking {
		t.Fatalf("follow-up state: %s", got.State)
	}
	merge := f.mergeOnLocalOrigin(t, candidate, "t1")
	f.writeGraphQL(t, "pr1", "MERGED", "SUCCESS", "APPROVED", "MERGEABLE", merge, candidate.GatedSHA)
	command := exec.Command(f.binary, "send", "t1", "Do not deliver after the merge")
	command.Dir, command.Env = f.repo, f.leadEnv
	output, err := command.CombinedOutput()
	if err == nil || !strings.Contains(string(output), "pr_merged") {
		t.Fatalf("send did not refresh the merged PR: %s %v", output, err)
	}
	f.waitTaskState(t, "t1", store.StateTornDown)
	task := f.mustTask(t, "t1")
	if task.State != store.StateTornDown || task.MergedRef != merge {
		t.Fatalf("merge left Worker open: state=%s ref=%s", task.State, task.MergedRef)
	}
	sandboxes, err := f.db.Sandboxes(context.Background(), f.project.ID)
	if err != nil || len(sandboxes) != 1 || sandboxes[0].TaskID != 0 {
		t.Fatalf("Sandbox retained: %#v %v", sandboxes, err)
	}
	assertSandboxUnlocked(t, f.env, f.repo, sandboxes[0].Path)
	f.requireNotice(t, "t1", "pr_merged")
	if log, err := os.ReadFile(f.ghLog); err != nil || strings.Contains(string(log), "pr merge") {
		t.Fatalf("watcher merged PR: %s %v", log, err)
	}
}
