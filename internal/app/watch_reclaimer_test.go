package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/store"
)

func TestReclaimerRechecksTaskOwnershipUnderSandboxStateLock(t *testing.T) {
	fixture := newStartFixture(t)
	ctx := context.Background()
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	taskID, err := db.CreateTask(ctx, fixture.project.ID, store.Task{Seq: 1, Type: "change", Title: "Terminal Task", Branch: "posse/t1", BaseRef: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE tasks SET state=? WHERE id=?`, string(store.StateTornDown), taskID); err != nil {
		t.Fatal(err)
	}
	task, err := db.TaskByID(ctx, fixture.project.ID, taskID)
	if err != nil {
		t.Fatal(err)
	}
	scratch, err := taskScratchPath(fixture.home, fixture.project, task)
	if err != nil {
		t.Fatal(err)
	}
	worktree := filepath.Join(scratch, "nested-worktree")
	if err := os.MkdirAll(filepath.Dir(worktree), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := gitOutput(ctx, fixture.repo, "worktree", "add", "--detach", worktree, "main"); err != nil {
		t.Fatal(err)
	}

	lock, err := acquireFileLock(ctx, db.Path+".mount-lock")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- fixture.service.reclaimProject(ctx, db, fixture.project, fixture.home) }()
	time.Sleep(100 * time.Millisecond)
	if _, err := os.Stat(worktree); err != nil {
		t.Fatalf("Reclaimer removed the Task scratch worktree before acquiring the shared lock: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE tasks SET state=? WHERE id=?`, string(store.StateWorking), taskID); err != nil {
		t.Fatal(err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(worktree); err != nil {
		t.Fatalf("Reclaimer removed a Task scratch worktree after the Task became live: %v", err)
	}
}

func TestProjectReclaimerDoesNotMarkUnavailableRepositoryAsCleaned(t *testing.T) {
	fixture := newStartFixture(t)
	ctx := context.Background()
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project := fixture.project
	project.Root = filepath.Join(fixture.home, "not-a-repository")
	marker := filepath.Join(fixture.home, "projects", project.Name, "project-reclaimer.stamp")
	fixture.service.startProjectReclaimer(ctx, db, project, fixture.home)
	if !fixture.service.waitForWatchMaintenance(time.Second) {
		t.Fatal("unavailable-repository Reclaimer did not finish")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("unavailable repository was marked cleaned: %v", err)
	}

	project.Root = fixture.repo
	fixture.service.startProjectReclaimer(ctx, db, project, fixture.home)
	if !fixture.service.waitForWatchMaintenance(time.Second) {
		t.Fatal("available-repository Reclaimer did not finish")
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("available repository did not complete Reclaimer pass: %v", err)
	}
}
