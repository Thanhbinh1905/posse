package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/store"
)

func saveExplicitAttachment(task store.Task, home string, project store.Project, supplied string) error {
	_, err := saveExplicitAttachments(task, home, project, []string{supplied})
	return err
}

func TestExplicitAttachmentRejectsNestedGitMetadata(t *testing.T) {
	home := t.TempDir()
	project := store.Project{Name: "shop"}
	task := store.Task{Seq: 1, WorktreePath: filepath.Join(t.TempDir(), "worktree")}
	if err := os.MkdirAll(task.WorktreePath, 0o700); err != nil {
		t.Fatal(err)
	}
	scratch, err := ensureTaskScratch(home, project, task)
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(scratch, "evidence", ".git")
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "config"), []byte("git metadata"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := saveExplicitAttachment(task, home, project, filepath.Join(scratch, "evidence")); err == nil || !strings.Contains(err.Error(), "Git metadata") {
		t.Fatalf("nested Git metadata attachment error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, "projects", project.Name, "tasks", "t1", "scratch", "evidence", ".git", "config")); !os.IsNotExist(err) {
		t.Fatalf("nested Git metadata was saved: %v", err)
	}
}

func TestExplicitAttachmentFromScratchRejectsEscapesAndCollisions(t *testing.T) {
	home := t.TempDir()
	project := store.Project{Name: "shop"}
	task := store.Task{Seq: 1, WorktreePath: filepath.Join(t.TempDir(), "worktree")}
	if err := os.MkdirAll(task.WorktreePath, 0o700); err != nil {
		t.Fatal(err)
	}
	scratch, err := ensureTaskScratch(home, project, task)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scratch, "same.txt"), []byte("source"), 0o600); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(home, "projects", project.Name, "tasks", "t1", "scratch", "same.txt")
	if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(destination, []byte("saved"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := saveExplicitAttachment(task, home, project, filepath.Join(scratch, "same.txt")); err == nil || !strings.Contains(err.Error(), "conflicts") {
		t.Fatalf("attachment collision error = %v", err)
	}
	if got, err := os.ReadFile(destination); err != nil || string(got) != "saved" {
		t.Fatalf("collision changed saved evidence: %q, %v", got, err)
	}
	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outside, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	escape := filepath.Join(scratch, "escape.txt")
	if err := os.Symlink(outside, escape); err != nil {
		t.Fatal(err)
	}
	if err := saveExplicitAttachment(task, home, project, escape); err == nil || !strings.Contains(err.Error(), "must stay inside") {
		t.Fatalf("scratch symlink escape error = %v", err)
	}
	foreign, err := ensureTaskScratch(home, project, store.Task{Seq: 2})
	if err != nil {
		t.Fatal(err)
	}
	foreignFile := filepath.Join(foreign, "foreign.txt")
	if err := os.WriteFile(foreignFile, []byte("foreign"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := saveExplicitAttachment(task, home, project, foreignFile); err == nil || !strings.Contains(err.Error(), "must stay inside") {
		t.Fatalf("foreign scratch attachment error = %v", err)
	}
	reserved := filepath.Join(scratch, "report.md")
	if err := os.WriteFile(reserved, []byte("not an attachment"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := saveExplicitAttachment(task, home, project, reserved); err == nil || !strings.Contains(err.Error(), "invalid attachment") {
		t.Fatalf("reserved attachment error = %v", err)
	}
	oversized := filepath.Join(scratch, "oversized.txt")
	file, err := os.Create(oversized)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Truncate(explicitAttachmentMaxBytes + 1); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if err := saveExplicitAttachment(task, home, project, oversized); err == nil || !strings.Contains(err.Error(), "size limit") {
		t.Fatalf("oversized attachment error = %v", err)
	}
}

func TestWorkspaceProtocolMakesRootContextExplicit(t *testing.T) {
	project := store.Project{Name: "stack", Kind: store.ProjectKindWorkspace}
	for _, test := range []struct {
		rootContext string
		want        string
	}{
		{"none", "Shared-root files are not selected and are not copied"},
		{"read-only", "explicitly selected as a bounded, read-only copy"},
		{"legacy", "writable copy of shared-root files"},
	} {
		protocol := workspaceProtocol(project, nil, test.rootContext)
		if !strings.Contains(protocol, test.want) {
			t.Errorf("root context %q protocol omits %q:\n%s", test.rootContext, test.want, protocol)
		}
		if strings.Contains(protocol, project.Root+"/<member>") {
			t.Errorf("workspace protocol exposes unselected Member source paths:\n%s", protocol)
		}
	}
}

func TestTeardownIncompleteHelpNamesFailedStep(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	home := filepath.Join(root, "posse")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project, err := db.CreateProject(ctx, "shop", root, "main")
	if err != nil {
		t.Fatal(err)
	}
	taskID, err := db.CreateTask(ctx, project.ID, store.Task{Seq: 1, Type: "research", Title: "Research report"})
	if err != nil {
		t.Fatal(err)
	}
	task, err := db.TaskByID(ctx, project.ID, taskID)
	if err != nil {
		t.Fatal(err)
	}
	service := testService(home, nil)
	err = service.teardownIncomplete(ctx, db, project, task, "Report attachment preservation", errors.New("fixture failure"))
	var failure *axi.Error
	if !errors.As(err, &failure) || failure.Code != "teardown_incomplete" {
		t.Fatalf("Teardown error = %#v", err)
	}
	if len(failure.Help) != 1 || !strings.Contains(failure.Help[0], "Report attachment preservation") || strings.Contains(failure.Help[0], "remaining pane or Sandbox process") {
		t.Fatalf("Teardown help = %#v", failure.Help)
	}
}
