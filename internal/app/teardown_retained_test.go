package app

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/thanhbinh1905/posse/internal/store"
)

func TestRecordTeardownRetainedPathRecognizesGitPermissionErrors(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenAt(filepath.Join(t.TempDir(), "posse.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project, err := db.CreateProject(ctx, "shop", t.TempDir(), "main")
	if err != nil {
		t.Fatal(err)
	}
	taskID, err := db.CreateTask(ctx, project.ID, store.Task{Seq: 1, Type: "change", Title: "Retained worktree"})
	if err != nil {
		t.Fatal(err)
	}
	task, err := db.TaskByID(ctx, project.ID, taskID)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "scratch", "nested-worktree")
	if err := recordTeardownRetainedPath(ctx, db, project, task, path, errors.New("git worktree remove: Permission denied")); err != nil {
		t.Fatalf("record permission notice: %v", err)
	}
	var count int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM notices WHERE task_id=? AND kind='teardown_path_retained'`, task.ID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("retained-path notices=%d err=%v; want 1", count, err)
	}
}
