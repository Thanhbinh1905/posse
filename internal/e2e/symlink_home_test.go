//go:build e2e

package e2e

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/store"
)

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
	if _, err := os.Stat(task.WorktreePath); !os.IsNotExist(err) {
		t.Fatalf("Watch did not reclaim the idle Sandbox: %v", err)
	}
	sandboxes, err = db.Sandboxes(context.Background(), f.projectID)
	if err != nil || len(sandboxes) != 0 {
		t.Fatalf("reclaimed Sandbox is still registered: %+v, %v", sandboxes, err)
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
