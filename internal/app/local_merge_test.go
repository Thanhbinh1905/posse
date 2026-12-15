package app

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/store"
)

func TestSelectedBranchRefValidatesOriginBranchWithoutEffects(t *testing.T) {
	root := filepath.Join(t.TempDir(), "repo")
	initRepo(t, root)
	remote := filepath.Join(t.TempDir(), "origin.git")
	if err := os.MkdirAll(remote, 0o700); err != nil {
		t.Fatal(err)
	}
	gitTest(t, remote, "init", "--bare", "-b", "main")
	gitTest(t, root, "remote", "add", "origin", remote)
	gitTest(t, root, "push", "origin", "main")
	gitTest(t, root, "branch", "staging")
	gitTest(t, root, "push", "origin", "staging")
	gitTest(t, root, "update-ref", "-d", "refs/remotes/origin/staging")

	ref, err := selectedBranchRef(context.Background(), root, "staging", "target")
	if err != nil || ref != "refs/remotes/origin/staging" {
		t.Fatalf("selected branch ref = %q, %v", ref, err)
	}
	if _, err := gitOutput(context.Background(), root, "rev-parse", "--verify", ref); err == nil {
		t.Fatal("branch validation created a remote-tracking ref before admission")
	}
	if _, err := selectedBranchRef(context.Background(), root, "missing", "target"); err == nil || !strings.Contains(err.Error(), "does not exist on origin") {
		t.Fatalf("missing origin branch error = %v", err)
	}
	if _, err := selectedBranchRef(context.Background(), root, "bad~name", "target"); err == nil || !strings.Contains(err.Error(), "not a valid Git branch name") {
		t.Fatalf("invalid branch name error = %v", err)
	}
}

func TestSyncTaskTargetFastForwardsTheFrozenNonDefaultBranch(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", store.StateWorking)
	baseSHA := strings.TrimSpace(gitTest(t, fixture.repo, "rev-parse", "refs/heads/main"))
	gitTest(t, fixture.repo, "branch", "staging", "main")
	gitTest(t, fixture.repo, "push", "origin", "staging")
	gitTest(t, fixture.root, "clone", fixture.remote, filepath.Join(fixture.root, "upstream"))
	upstream := filepath.Join(fixture.root, "upstream")
	gitTest(t, upstream, "config", "user.name", "Test User")
	gitTest(t, upstream, "config", "user.email", "test@example.com")
	gitTest(t, upstream, "checkout", "staging")
	if err := os.WriteFile(filepath.Join(upstream, "staging.txt"), []byte("new target commit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, upstream, "add", "staging.txt")
	gitTest(t, upstream, "commit", "-m", "advance staging")
	gitTest(t, upstream, "push", "origin", "staging")

	task := store.Task{TargetBranch: "staging"}
	result, err := fixture.service.syncTaskTarget(context.Background(), fixture.db, fixture.project, task)
	if err != nil || result.Status != "updated" {
		t.Fatalf("sync target result = %+v, %v", result, err)
	}
	if got := strings.TrimSpace(gitTest(t, fixture.repo, "rev-parse", "refs/heads/staging")); got != strings.TrimSpace(gitTest(t, upstream, "rev-parse", "staging")) {
		t.Fatalf("local staging tip = %s, want remote staging tip", got)
	}
	if got := strings.TrimSpace(gitTest(t, fixture.repo, "rev-parse", "refs/heads/main")); got != baseSHA {
		t.Fatalf("syncing staging changed default branch to %s", got)
	}
}

func TestLocalMergeRefusesIdenticalUntrackedIncomingFile(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	worktree := filepath.Join(root, "worktree")
	initRepo(t, repo)
	gitTest(t, repo, "worktree", "add", "-b", "posse/t1", worktree, "main")
	localPath := filepath.Join(repo, "selected.txt")
	localContents := []byte("selected input\n")
	if err := os.WriteFile(localPath, localContents, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktree, "selected.txt"), localContents, 0o644); err != nil {
		t.Fatal(err)
	}
	gitTest(t, worktree, "add", "selected.txt")
	gitTest(t, worktree, "commit", "-m", "add selected file")
	gatedSHA := strings.TrimSpace(gitTest(t, worktree, "rev-parse", "HEAD"))
	beforeRef := strings.TrimSpace(gitTest(t, repo, "rev-parse", "refs/heads/main"))
	beforeIndex := gitTest(t, repo, "diff", "--cached", "--binary")
	beforeMode, err := os.Stat(localPath)
	if err != nil {
		t.Fatal(err)
	}
	project := store.Project{Root: repo, DefaultBranch: "main"}
	task := store.Task{Branch: "posse/t1", TargetBranch: "main", WorktreePath: worktree, GatedSHA: gatedSHA}
	err = mergeLocal(context.Background(), project, task)
	if err == nil || !strings.Contains(err.Error(), "selected.txt") {
		t.Fatalf("merge error = %v, want collision naming selected.txt", err)
	}
	if got := strings.TrimSpace(gitTest(t, repo, "rev-parse", "refs/heads/main")); got != beforeRef {
		t.Fatalf("main moved across collision: got %s, want %s", got, beforeRef)
	}
	if got := strings.TrimSpace(gitTest(t, repo, "rev-parse", "refs/heads/posse/t1")); got != gatedSHA {
		t.Fatalf("Task ref changed across collision: got %s, want %s", got, gatedSHA)
	}
	if got, err := os.ReadFile(localPath); err != nil || string(got) != string(localContents) {
		t.Fatalf("untracked bytes = %q, %v", got, err)
	}
	afterMode, err := os.Stat(localPath)
	if err != nil || afterMode.Mode() != beforeMode.Mode() {
		t.Fatalf("untracked mode = %v, %v; want %v", afterMode.Mode(), err, beforeMode.Mode())
	}
	if got := gitTest(t, repo, "diff", "--cached", "--binary"); got != beforeIndex {
		t.Fatalf("index changed across collision: got %q, want %q", got, beforeIndex)
	}
}

func TestLocalMergeCrashLeavesPartialStateAndRetryRefusesLock(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	worktree := filepath.Join(root, "worktree")
	initRepo(t, repo)
	gitTest(t, repo, "worktree", "add", "-b", "posse/t1", worktree, "main")
	if err := os.WriteFile(filepath.Join(worktree, "README.md"), []byte("incoming task change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitTest(t, worktree, "add", "README.md")
	gitTest(t, worktree, "commit", "-m", "task change")
	gatedSHA := strings.TrimSpace(gitTest(t, worktree, "rev-parse", "HEAD"))
	beforeRef := strings.TrimSpace(gitTest(t, repo, "rev-parse", "refs/heads/main"))
	hookDir := filepath.Join(repo, ".git", "hooks")
	if err := os.MkdirAll(hookDir, 0o700); err != nil {
		t.Fatal(err)
	}
	hook := "#!/bin/sh\nwhile read old new ref; do\n [ \"$ref\" = refs/heads/main ] || continue\n [ \"$1\" = prepared ] || continue\n kill -KILL \"$PPID\"\n exit 0\ndone\n"
	if err := os.WriteFile(filepath.Join(hookDir, "reference-transaction"), []byte(hook), 0o700); err != nil {
		t.Fatal(err)
	}
	project := store.Project{Root: repo, DefaultBranch: "main"}
	task := store.Task{Branch: "posse/t1", TargetBranch: "main", WorktreePath: worktree, GatedSHA: gatedSHA}
	if err := mergeLocal(context.Background(), project, task); err == nil {
		t.Fatal("merge unexpectedly survived the simulated SIGKILL")
	}
	if got := strings.TrimSpace(gitTest(t, repo, "rev-parse", "refs/heads/main")); got != beforeRef {
		t.Fatalf("main ref moved after crash: got %s, want %s", got, beforeRef)
	}
	if got, err := os.ReadFile(filepath.Join(repo, "README.md")); err != nil || string(got) != "incoming task change\n" {
		t.Fatalf("partial worktree content = %q, %v", got, err)
	}
	if got := strings.TrimSpace(gitTest(t, repo, "diff", "--cached", "--name-only")); got != "README.md" {
		t.Fatalf("partial index paths = %q, want README.md", got)
	}
	lockPath := filepath.Join(repo, ".git", "HEAD.lock")
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("expected Git to leave HEAD.lock after SIGKILL: %v", err)
	}
	if err := mergeLocal(context.Background(), project, task); err == nil || !strings.Contains(err.Error(), lockPath) {
		t.Fatalf("retry error = %v, want refusal naming stale lock %s", err, lockPath)
	}
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("retry removed the Git lock: %v", err)
	}
}

func TestLocalMergeCancellationPreservesPartialStateAndRefusesRetry(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	worktree := filepath.Join(root, "worktree")
	initRepo(t, repo)
	gitTest(t, repo, "worktree", "add", "-b", "posse/t1", worktree, "main")
	if err := os.WriteFile(filepath.Join(worktree, "README.md"), []byte("incoming task change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitTest(t, worktree, "add", "README.md")
	gitTest(t, worktree, "commit", "-m", "task change")
	gatedSHA := strings.TrimSpace(gitTest(t, worktree, "rev-parse", "HEAD"))
	beforeRef := strings.TrimSpace(gitTest(t, repo, "rev-parse", "refs/heads/main"))
	hookDir := filepath.Join(repo, ".git", "hooks")
	if err := os.MkdirAll(hookDir, 0o700); err != nil {
		t.Fatal(err)
	}
	hook := "#!/bin/sh\nwhile read old new ref; do\n [ \"$ref\" = refs/heads/main ] || continue\n [ \"$1\" = prepared ] || continue\n printf ready > \"" + filepath.Join(repo, "cancel-ready") + "\"\n sleep 5\ndone\n"
	if err := os.WriteFile(filepath.Join(hookDir, "reference-transaction"), []byte(hook), 0o700); err != nil {
		t.Fatal(err)
	}
	project := store.Project{Root: repo, DefaultBranch: "main"}
	task := store.Task{Branch: "posse/t1", TargetBranch: "main", WorktreePath: worktree, GatedSHA: gatedSHA}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	finished := make(chan error, 1)
	go func() { finished <- mergeLocal(ctx, project, task) }()
	deadline := time.Now().Add(4 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(repo, "cancel-ready")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Git did not reach the prepared ref transaction")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := <-finished; err == nil {
		t.Fatal("merge unexpectedly succeeded after cancellation")
	}
	if got := strings.TrimSpace(gitTest(t, repo, "rev-parse", "refs/heads/main")); got != beforeRef {
		t.Fatalf("main ref moved after cancellation: got %s, want %s", got, beforeRef)
	}
	if got, err := os.ReadFile(filepath.Join(repo, "README.md")); err != nil || string(got) != "incoming task change\n" {
		t.Fatalf("partial worktree content = %q, %v", got, err)
	}
	if got := strings.TrimSpace(gitTest(t, repo, "diff", "--cached", "--name-only")); got != "README.md" {
		t.Fatalf("partial index paths = %q, want README.md", got)
	}
	lockPath := filepath.Join(repo, ".git", "HEAD.lock")
	if err := mergeLocal(context.Background(), project, task); err == nil || !strings.Contains(err.Error(), lockPath) {
		t.Fatalf("retry error = %v, want refusal naming %s", err, lockPath)
	}
	if got := strings.TrimSpace(gitTest(t, repo, "rev-parse", "refs/heads/main")); got != beforeRef {
		t.Fatalf("retry moved main: got %s, want %s", got, beforeRef)
	}
}

func TestLocalMergeRefusesGitLockWithoutRemovingIt(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	worktree := filepath.Join(root, "worktree")
	initRepo(t, repo)
	gitTest(t, repo, "worktree", "add", "-b", "posse/t1", worktree, "main")
	if err := os.WriteFile(filepath.Join(worktree, "change.txt"), []byte("task change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitTest(t, worktree, "add", "change.txt")
	gitTest(t, worktree, "commit", "-m", "task change")
	gatedSHA := strings.TrimSpace(gitTest(t, worktree, "rev-parse", "HEAD"))
	lockPath := filepath.Join(repo, ".git", "HEAD.lock")
	if err := os.WriteFile(lockPath, []byte("locked\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	beforeRef := strings.TrimSpace(gitTest(t, repo, "rev-parse", "refs/heads/main"))
	project := store.Project{Root: repo, DefaultBranch: "main"}
	task := store.Task{Branch: "posse/t1", TargetBranch: "main", WorktreePath: worktree, GatedSHA: gatedSHA}
	err := mergeLocal(context.Background(), project, task)
	if err == nil || !strings.Contains(err.Error(), lockPath) || !strings.Contains(err.Error(), "Posse will not remove Git locks") {
		t.Fatalf("merge error = %v, want lock path and recovery guidance", err)
	}
	if got := strings.TrimSpace(gitTest(t, repo, "rev-parse", "refs/heads/main")); got != beforeRef {
		t.Fatalf("main moved with a Git lock present: got %s, want %s", got, beforeRef)
	}
	if got, err := os.ReadFile(lockPath); err != nil || string(got) != "locked\n" {
		t.Fatalf("Git lock changed: %q, %v", got, err)
	}
}

func TestLocalMergeRefusesUnmergedRootIndex(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	worktree := filepath.Join(root, "worktree")
	initRepo(t, repo)
	gitTest(t, repo, "worktree", "add", "-b", "posse/t1", worktree, "main")
	if err := os.WriteFile(filepath.Join(worktree, "README.md"), []byte("task edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitTest(t, worktree, "add", "README.md")
	gitTest(t, worktree, "commit", "-m", "task edit")
	gatedSHA := strings.TrimSpace(gitTest(t, worktree, "rev-parse", "HEAD"))
	gitTest(t, repo, "checkout", "-b", "lead-work")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("lead edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "add", "README.md")
	gitTest(t, repo, "commit", "-m", "lead edit")
	gitTest(t, repo, "checkout", "main")
	if err := os.WriteFile(filepath.Join(repo, "main.txt"), []byte("main change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "add", "main.txt")
	gitTest(t, repo, "commit", "-m", "main change")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("main edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "add", "README.md")
	gitTest(t, repo, "commit", "-m", "main overlap")
	mergeOutput, mergeErr := exec.Command("git", "-C", repo, "merge", "--no-commit", "--no-ff", "lead-work").CombinedOutput()
	if mergeErr == nil || !strings.Contains(string(mergeOutput), "CONFLICT") {
		t.Fatalf("fixture did not produce a merge conflict: err=%v output=%s", mergeErr, mergeOutput)
	}
	beforeRef := strings.TrimSpace(gitTest(t, repo, "rev-parse", "refs/heads/main"))
	project := store.Project{Root: repo, DefaultBranch: "main"}
	task := store.Task{Branch: "posse/t1", TargetBranch: "main", WorktreePath: worktree, GatedSHA: gatedSHA}
	err := mergeLocal(context.Background(), project, task)
	if err == nil || !strings.Contains(err.Error(), "unmerged paths") || !strings.Contains(err.Error(), "README.md") {
		t.Fatalf("merge error = %v, want unmerged README.md refusal", err)
	}
	if got := strings.TrimSpace(gitTest(t, repo, "rev-parse", "refs/heads/main")); got != beforeRef {
		t.Fatalf("main moved across unmerged index: got %s, want %s", got, beforeRef)
	}
	if got := strings.TrimSpace(gitTest(t, repo, "rev-parse", "refs/heads/posse/t1")); got != gatedSHA {
		t.Fatalf("Task ref changed across unmerged index: got %s, want %s", got, gatedSHA)
	}
}

func TestLocalMergeRefusesStagedTrackedOverlap(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	worktree := filepath.Join(root, "worktree")
	initRepo(t, repo)
	gitTest(t, repo, "worktree", "add", "-b", "posse/t1", worktree, "main")
	if err := os.WriteFile(filepath.Join(worktree, "README.md"), []byte("task edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitTest(t, worktree, "add", "README.md")
	gitTest(t, worktree, "commit", "-m", "task overlap")
	gatedSHA := strings.TrimSpace(gitTest(t, worktree, "rev-parse", "HEAD"))
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("staged user edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "add", "README.md")
	beforeRef := strings.TrimSpace(gitTest(t, repo, "rev-parse", "refs/heads/main"))
	beforeIndex := gitTest(t, repo, "diff", "--cached", "--binary")
	project := store.Project{Root: repo, DefaultBranch: "main"}
	task := store.Task{Branch: "posse/t1", TargetBranch: "main", WorktreePath: worktree, GatedSHA: gatedSHA}
	err := mergeLocal(context.Background(), project, task)
	if err == nil || !strings.Contains(err.Error(), "README.md") {
		t.Fatalf("merge error = %v, want staged overlap naming README.md", err)
	}
	if got := strings.TrimSpace(gitTest(t, repo, "rev-parse", "refs/heads/main")); got != beforeRef {
		t.Fatalf("main moved across overlap: got %s, want %s", got, beforeRef)
	}
	if got, err := os.ReadFile(filepath.Join(repo, "README.md")); err != nil || string(got) != "staged user edit\n" {
		t.Fatalf("staged bytes = %q, %v", got, err)
	}
	if got := gitTest(t, repo, "diff", "--cached", "--binary"); got != beforeIndex {
		t.Fatalf("index changed across overlap: got %q, want %q", got, beforeIndex)
	}
}

func TestLocalMergePreservesUnrelatedStagedAndUnstagedRootChanges(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	worktree := filepath.Join(root, "worktree")
	initRepo(t, repo)
	gitTest(t, repo, "worktree", "add", "-b", "posse/t1", worktree, "main")
	if err := os.WriteFile(filepath.Join(worktree, "change.txt"), []byte("task change\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, worktree, "add", "change.txt")
	gitTest(t, worktree, "commit", "-m", "task change")
	gatedSHA := strings.TrimSpace(gitTest(t, worktree, "rev-parse", "HEAD"))
	stagedPath := filepath.Join(repo, "README.md")
	if err := os.WriteFile(stagedPath, []byte("staged user change\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "add", "README.md")
	if err := os.WriteFile(filepath.Join(repo, "other.txt"), []byte("unstaged user change\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stagedIndex := gitTest(t, repo, "diff", "--cached", "--binary")
	project := store.Project{Root: repo, DefaultBranch: "main"}
	task := store.Task{Branch: "posse/t1", TargetBranch: "main", WorktreePath: worktree, GatedSHA: gatedSHA}
	if err := mergeLocal(context.Background(), project, task); err != nil {
		t.Fatalf("merge with unrelated root work: %v", err)
	}
	if got := strings.TrimSpace(gitTest(t, repo, "rev-parse", "refs/heads/main")); got != gatedSHA {
		t.Fatalf("main tip = %s, want %s", got, gatedSHA)
	}
	if got, err := os.ReadFile(stagedPath); err != nil || string(got) != "staged user change\n" {
		t.Fatalf("staged bytes = %q, %v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(repo, "other.txt")); err != nil || string(got) != "unstaged user change\n" {
		t.Fatalf("unstaged bytes = %q, %v", got, err)
	}
	if got := gitTest(t, repo, "diff", "--cached", "--binary"); got != stagedIndex {
		t.Fatalf("index changed during local merge: got %q, want %q", got, stagedIndex)
	}
}

func TestLocalMergeUsesFrozenNonDefaultTarget(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	worktree := filepath.Join(root, "worktree")
	initRepo(t, repo)
	gitTest(t, repo, "branch", "staging")
	gitTest(t, repo, "worktree", "add", "-b", "posse/t1", worktree, "refs/heads/staging")
	if err := os.WriteFile(filepath.Join(worktree, "change.txt"), []byte("staging change\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, worktree, "add", "change.txt")
	gitTest(t, worktree, "commit", "-m", "staging change")
	gatedSHA := strings.TrimSpace(gitTest(t, worktree, "rev-parse", "HEAD"))

	project := store.Project{Root: repo, DefaultBranch: "main"}
	task := store.Task{Branch: "posse/t1", TargetBranch: "staging", WorktreePath: worktree, GatedSHA: gatedSHA}
	if err := verifyFastForward(context.Background(), project, task); err != nil {
		t.Fatalf("verify selected target: %v", err)
	}
	if err := mergeLocal(context.Background(), project, task); err != nil {
		t.Fatalf("merge selected target: %v", err)
	}
	if got := strings.TrimSpace(gitTest(t, repo, "rev-parse", "refs/heads/staging")); got != gatedSHA {
		t.Fatalf("staging tip = %s, want Task tip %s", got, gatedSHA)
	}
	if _, err := gitOutput(context.Background(), repo, "cat-file", "-e", "refs/heads/main:change.txt"); err == nil {
		t.Fatal("local Merge changed the Project default branch instead of staging")
	}
}
