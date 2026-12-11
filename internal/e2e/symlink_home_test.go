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

	"github.com/thanhbinh1905/posse/internal/store"
)

func TestSymlinkHomePublish(t *testing.T) {
	f := newWorkerTabsFixtureWithOptions(t, workerTabsOptions{symlinkHome: true})
	remote := filepath.Join(f.root, "origin.git")
	gitTest(t, f.env, f.repo, "remote", "set-url", "origin", "https://github.com/acme/shop")
	gitTest(t, f.env, f.repo, "config", "url.file://"+remote+".insteadOf", "https://github.com/acme/shop")
	if err := os.WriteFile(filepath.Join(f.root, "bin", "gh"), []byte(readTestFile(t, "testdata/t205_fake_forge.py")), 0o700); err != nil {
		t.Fatal(err)
	}
	f.env = setEnv(f.env, "POSSE_TEST_REMOTE", remote)
	f.leadEnv = setEnv(f.leadEnv, "POSSE_TEST_REMOTE", remote)
	runPosse(t, f.binary, f.repo, f.env, "config", "set", "defaults.merge_mode", "pr", "--project", "shop")
	task := f.start(t, "t1", "Symlink home publish", "symlink-publish")
	if err := os.WriteFile(filepath.Join(task.WorktreePath, "change.txt"), []byte("change\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, f.env, task.WorktreePath, "add", "change.txt")
	gitTest(t, f.env, task.WorktreePath, "commit", "-m", "Change fixture")
	workerEnv := setEnv(f.leadEnv, "HERDR_PANE_ID", task.PaneID)
	workerEnv = setEnv(workerEnv, "HERDR_WORKSPACE_ID", task.HerdrWorkspaceID)
	workerEnv = setEnv(workerEnv, "POSSE_WORKER_HOME", f.home)
	workerEnv = taskAuthorGenerationEnv(workerEnv)
	escape := filepath.Join(task.WorktreePath, "outside")
	if err := os.Symlink(f.repo, escape); err != nil {
		t.Fatal(err)
	}
	command := exec.Command(f.binary, "publish", "Must not publish from another checkout")
	command.Dir, command.Env = escape, workerEnv
	if output, err := command.CombinedOutput(); err == nil || !strings.Contains(string(output), "publish must run inside this Worker's Task Sandbox") {
		t.Fatalf("publication accepted an escaping symlink: %v: %s", err, output)
	}
	if err := os.Remove(escape); err != nil {
		t.Fatal(err)
	}
	physical, err := filepath.EvalSymlinks(task.WorktreePath)
	if err != nil {
		t.Fatal(err)
	}
	for _, cwd := range []string{task.WorktreePath, physical} {
		output := runPosse(t, f.binary, cwd, workerEnv, "publish", "Publish through a symlinked home", "--verify", "fixture commit exists", "--proof", "CLI publication regression", "--risk", "Rollback: revert the fixture commit")
		if !strings.Contains(output, "https://github.com/acme/shop/pull/") {
			t.Fatalf("publish did not return a PR URL: %s", output)
		}
	}
	want := strings.TrimSpace(gitTest(t, f.env, task.WorktreePath, "rev-parse", "HEAD"))
	got := strings.TrimSpace(gitTest(t, f.env, remote, "rev-parse", task.Branch))
	if got != want {
		t.Fatalf("publication did not push the Task: remote=%s want=%s", got, want)
	}
	db, err := store.OpenReadOnly(f.home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	verified, err := db.WasVerifiedTaskHead(context.Background(), task.ID, want)
	if err != nil || !verified {
		t.Fatalf("publication did not record the verified head: %v, %v", verified, err)
	}
	f.exitWorker(t, "t1")
}

func TestSymlinkHomeSandboxLifecycle(t *testing.T) {
	f := newWorkerTabsFixtureWithOptions(t, workerTabsOptions{symlinkHome: true})
	task := f.start(t, "t1", "Symlink home worker", "symlink-home")
	if task.SandboxID == 0 {
		t.Fatal("start did not acquire a Sandbox")
	}
	listing := gitTest(t, f.env, f.repo, "worktree", "list", "--porcelain")
	if !strings.Contains(listing, "locked posse: held by t1") {
		t.Fatalf("Sandbox is not locked: %s", listing)
	}
	f.fail(t, "t1")
	f.exitWorker(t, "t1")
	runPosse(t, f.binary, f.repo, f.leadEnv, "teardown", "t1", "--discard", "--user-approved", "Discard the symlink home test Task")
	db, err := store.OpenReadOnly(f.home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	sandboxes, err := db.Sandboxes(context.Background(), f.projectID)
	if err != nil || len(sandboxes) != 1 || sandboxes[0].State != "idle" {
		t.Fatalf("Sandbox was not released: %+v, %v", sandboxes, err)
	}
	listing = gitTest(t, f.env, f.repo, "worktree", "list", "--porcelain")
	if strings.Contains(listing, "locked") {
		t.Fatalf("released Sandbox is still locked: %s", listing)
	}

	runPosse(t, f.binary, f.repo, f.env, "config", "set", "pool.keep_idle", "0")
	stamp := filepath.Join(f.home, "projects", "shop", "project-reclaimer.stamp")
	if err := os.Remove(stamp); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	runWatchPass(t, f.binary, f.repo, f.leadEnv)
	var pathErr error
	if !waitForCondition(10*time.Second, func() bool {
		_, pathErr = os.Stat(task.WorktreePath)
		sandboxes, err = db.Sandboxes(context.Background(), f.projectID)
		return os.IsNotExist(pathErr) && err == nil && len(sandboxes) == 0
	}) {
		watchLog, _ := os.ReadFile(filepath.Join(f.home, "projects", "shop", "watch.log"))
		t.Fatalf("Watch did not finish reclaiming the idle Sandbox: path=%v sandboxes=%+v err=%v\n%s", pathErr, sandboxes, err, watchLog)
	}

	stale := filepath.Join(f.home, "pool", "shop", "sandbox-999")
	gitTest(t, f.env, f.repo, "worktree", "add", "--detach", stale, "main")
	if err := os.RemoveAll(stale); err != nil {
		t.Fatal(err)
	}
	output := runPosse(t, f.binary, f.repo, f.leadEnv, "pool", "prune", "--yes")
	if !strings.Contains(output, "sandbox-999") {
		t.Fatalf("prune did not find the stale Sandbox: %s", output)
	}
	listing = gitTest(t, f.env, f.repo, "worktree", "list", "--porcelain")
	if strings.Contains(listing, "sandbox-") {
		t.Fatalf("Sandbox registration survived reclaim/prune: %s", listing)
	}
}
