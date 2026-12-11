package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

func symlinkHome(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	home := filepath.Join(root, "home")
	alias := filepath.Join(root, "alias")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(home, alias); err != nil {
		t.Fatal(err)
	}
	return home, alias
}

func TestSymlinkHomeWorkspaceMatchesTaskPath(t *testing.T) {
	home, alias := symlinkHome(t)
	task := store.Task{Seq: 1, PaneID: "worker:p1", PaneLabel: "posse:shop:t1", WorktreePath: alias}
	for _, source := range []string{"root", "linked", "pane"} {
		t.Run(source, func(t *testing.T) {
			workspace := herdr.Workspace{WorkspaceID: "worker"}
			snapshot := herdr.Snapshot{}
			switch source {
			case "root":
				workspace.Root = home
			case "linked":
				workspace.Worktree.IsLinkedWorktree = true
				workspace.Worktree.CheckoutPath = home
			case "pane":
				snapshot.Panes = []herdr.Pane{{PaneID: task.PaneID, WorkspaceID: "worker", Label: task.PaneLabel, CWD: home}}
			}
			if !workspaceMatchesTaskPath(snapshot, workspace, task, alias) {
				t.Fatal("workspace did not match its aliased Task path")
			}
			if workspaceMatchesTaskPath(snapshot, workspace, task, t.TempDir()) {
				t.Fatal("workspace matched a different Task path")
			}
		})
	}
}

func TestSymlinkHomeCandidateCommands(t *testing.T) {
	f := newPRMergeFixture(t, "pr", store.StateWorking)
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(f.root, alias); err != nil {
		t.Fatal(err)
	}
	f.home = filepath.Join(alias, "posse")
	f.worktree = filepath.Join(alias, "sandbox")
	f.service.Home = f.home
	if _, err := f.db.ExecContext(context.Background(), `UPDATE tasks SET worktree_path=? WHERE id=?`, f.worktree, f.task.ID); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.worktree, ".gitignore"), []byte("app.yaml\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, f.worktree, "add", ".gitignore")
	gitTest(t, f.worktree, "commit", "-m", "Ignore local configuration")
	if err := os.WriteFile(filepath.Join(f.worktree, "app.yaml"), []byte("local: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.home, "projects", "shop", "config.toml"), []byte("[pipeline]\ncandidate_files = [\"app.yaml\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	installFullPipelinePlan(t, f)
	submitThroughCLI(t, f)
	candidate, err := f.db.LatestValidationCandidate(context.Background(), f.task.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if contents, err := os.ReadFile(filepath.Join(candidate.WorktreePath, "app.yaml")); err != nil || string(contents) != "local: true\n" {
		t.Fatalf("candidate local file = %q, %v", contents, err)
	}
	if code, output, stderr := runCandidateCLI(t, f, candidate, "validate", "status"); code != 0 {
		t.Fatalf("candidate status exit=%d output=%s stderr=%s", code, output, stderr)
	}
	if code, output, stderr := runCandidateCLI(t, f, candidate, "publish", "Candidate publication"); code != 1 || !strings.Contains(output+stderr, "validation_review_required") {
		t.Fatalf("candidate publication did not reach the review gate: exit=%d output=%s stderr=%s", code, output, stderr)
	}
	if code, output, stderr := runCandidateCLI(t, f, candidate, "signal", "done", "Candidate submitted"); code != 0 {
		t.Fatalf("candidate done exit=%d output=%s stderr=%s", code, output, stderr)
	}
}

func TestSymlinkHomeWorktreeRegistration(t *testing.T) {
	ctx := context.Background()
	home, alias := symlinkHome(t)
	repo := filepath.Join(t.TempDir(), "repo")
	initRepo(t, repo)
	path := filepath.Join(alias, "pool", "shop", "sandbox-1")
	gitTest(t, repo, "worktree", "add", "--detach", path)
	for _, missing := range []bool{false, true} {
		if missing {
			if err := os.RemoveAll(path); err != nil {
				t.Fatal(err)
			}
		}
		registered, err := gitWorktreeRegistered(ctx, repo, path)
		if err != nil || !registered {
			t.Fatalf("registered (missing=%v) = %v, %v", missing, registered, err)
		}
		if _, err := sandboxLockReason(ctx, repo, path); err != nil {
			t.Fatalf("lock lookup (missing=%v): %v", missing, err)
		}
	}
	if err := removeStaleWorktreeRegistration(ctx, repo, path); err != nil {
		t.Fatal(err)
	}
	if registered, err := gitWorktreeRegistered(ctx, repo, filepath.Join(home, "pool", "shop", "sandbox-1")); err != nil || registered {
		t.Fatalf("stale registration survived removal: %v, %v", registered, err)
	}
}

func TestSymlinkHomeScratchReclaim(t *testing.T) {
	ctx := context.Background()
	home, alias := symlinkHome(t)
	repo := filepath.Join(t.TempDir(), "repo")
	initRepo(t, repo)
	root := filepath.Join(alias, "scratch", "shop", "t1")
	path := filepath.Join(root, "checkout")
	gitTest(t, repo, "worktree", "add", "--detach", path)
	if !reclaimerWorktreeInsideRoot(filepath.Join(home, "scratch", "shop", "t1", "checkout"), root) {
		t.Fatal("reclaimer did not recognize worktree under symlinked home")
	}
	if err := removeTaskScratchWorktrees(ctx, repo, root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("scratch worktree survived reclaim: %v", err)
	}
}

func TestSymlinkHomeStaleSandboxPrune(t *testing.T) {
	ctx := context.Background()
	for _, kind := range []string{"repository", "workspace"} {
		t.Run(kind, func(t *testing.T) {
			workspace := kind == "workspace"
			_, alias := symlinkHome(t)
			db, err := store.Open(alias)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := db.Close(); err != nil {
					t.Error(err)
				}
			})
			projectRoot := t.TempDir()
			repo := filepath.Join(projectRoot, "backend")
			initRepo(t, repo)
			var project store.Project
			if workspace {
				project, err = db.CreateWorkspaceProject(ctx, "shop", projectRoot, []store.ProjectRepo{{Name: "backend", Path: "backend", DefaultBranch: "main", Status: store.RepoActive}})
			} else {
				project, err = db.CreateProject(ctx, "shop", repo, "main")
			}
			if err != nil {
				t.Fatal(err)
			}
			sandbox := store.Sandbox{ID: 1, Path: filepath.Join(alias, "pool", "shop", "sandbox-1"), State: "idle"}
			path := sandbox.Path
			if workspace {
				path = filepath.Join(path, "backend")
			}
			gitTest(t, repo, "worktree", "add", "--detach", path)
			if err := os.RemoveAll(sandbox.Path); err != nil {
				t.Fatal(err)
			}
			items, err := staleOwnedWorktreeItems(ctx, db, project, alias, []store.Sandbox{sandbox})
			if err != nil || len(items) != 1 || items[0].sandbox.ID != sandbox.ID {
				t.Fatalf("stale Sandbox not found: %+v, %v", items, err)
			}
			sandbox.State = "held"
			items, err = staleOwnedWorktreeItems(ctx, db, project, alias, []store.Sandbox{sandbox})
			if err != nil || len(items) != 0 {
				t.Fatalf("held Sandbox must not be pruned: %+v, %v", items, err)
			}
		})
	}
}
