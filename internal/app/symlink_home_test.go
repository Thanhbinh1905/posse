package app

import (
	"os"
	"path/filepath"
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
