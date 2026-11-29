package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/store"
)

func TestRemoveScratchWorktreesBeforeScratchDirectory(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	if _, err := gitOutput(context.Background(), repo, "branch", "scratch-work"); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(root, "posse")
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project, err := db.CreateProject(context.Background(), "shop", repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	taskID, err := db.CreateTask(context.Background(), project.ID, store.Task{Seq: 1, Type: "change", Title: "Task", Branch: "posse/task", BaseRef: "main"})
	if err != nil {
		t.Fatal(err)
	}
	task, err := db.TaskByID(context.Background(), project.ID, taskID)
	if err != nil {
		t.Fatal(err)
	}
	scratch, err := ensureTaskScratch(home, project, task)
	if err != nil {
		t.Fatal(err)
	}
	worktree := filepath.Join(scratch, "nested-worktree")
	if _, err := gitOutput(context.Background(), repo, "worktree", "add", worktree, "scratch-work"); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(worktree); err != nil {
		t.Fatal(err)
	}
	if err := removeTaskScratchWorktrees(context.Background(), repo, scratch); err != nil {
		t.Fatal(err)
	}
	if err := removeTaskScratch(home, project, task); err != nil {
		t.Fatal(err)
	}
	listed, err := gitOutput(context.Background(), repo, "worktree", "list", "--porcelain")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(listed, filepath.Clean(worktree)) || strings.Contains(listed, "prunable") {
		t.Fatalf("scratch worktree registration remains: %s", listed)
	}
	if _, err := os.Stat(worktree); !os.IsNotExist(err) {
		t.Fatalf("scratch worktree path still exists: %v", err)
	}
}
