package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/store"
)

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

func TestReportAttachmentGitArgsOmitEmptyBaseRef(t *testing.T) {
	got := reportAttachmentGitArgs("", "HEAD", false)
	want := [][]string{
		{"diff", "--name-only", "-z", "HEAD"},
		{"ls-files", "--others", "--exclude-standard", "-z"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Git argv = %#v, want %#v", got, want)
	}
	withBase := reportAttachmentGitArgs("main", "HEAD", true)
	if !reflect.DeepEqual(withBase[0], []string{"diff", "--name-only", "-z", "--merge-base", "main", "HEAD"}) {
		t.Fatalf("base-relative Git argv = %#v", withBase[0])
	}
	withoutMergeBase := reportAttachmentGitArgs("tree", "HEAD", false)
	if !reflect.DeepEqual(withoutMergeBase[0], []string{"diff", "--name-only", "-z", "tree", "HEAD"}) {
		t.Fatalf("tree-relative Git argv = %#v", withoutMergeBase[0])
	}
	deletedWithoutMergeBase := reportDeletedGitArgs("tree", false)
	if !reflect.DeepEqual(deletedWithoutMergeBase[0], []string{"diff", "--diff-filter=D", "--name-only", "-z", "tree", "HEAD"}) {
		t.Fatalf("tree-relative deleted-file Git argv = %#v", deletedWithoutMergeBase[0])
	}
	deletedWithMergeBase := reportDeletedGitArgs("main", true)
	if !reflect.DeepEqual(deletedWithMergeBase[0], []string{"diff", "--diff-filter=D", "--name-only", "-z", "--merge-base", "main", "HEAD"}) {
		t.Fatalf("base-relative deleted-file Git argv = %#v", deletedWithMergeBase[0])
	}
	for _, command := range got {
		for _, arg := range command {
			if arg == "" {
				t.Fatalf("Git argv contains an empty argument: %#v", command)
			}
		}
	}
}

func TestWorkspaceRootReportAttachmentsIncludeOnlyChangedSharedFiles(t *testing.T) {
	sandboxRoot := filepath.Join(t.TempDir(), "sandbox")
	for path, contents := range map[string]string{
		filepath.Join(sandboxRoot, "unchanged.txt"):           "same\n",
		filepath.Join(sandboxRoot, "changed.txt"):             "original\n",
		filepath.Join(sandboxRoot, "report.md"):               "canonical report\n",
		filepath.Join(sandboxRoot, ".git", "hidden"):          "metadata\n",
		filepath.Join(sandboxRoot, "backend", "evidence.txt"): "member evidence\n",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	members := map[string]bool{"backend": true}
	baselineFiles, err := workspaceRootFileStates(sandboxRoot, members)
	if err != nil {
		t.Fatal(err)
	}
	for path, contents := range map[string]string{
		filepath.Join(sandboxRoot, "changed.txt"): "edited\n",
		filepath.Join(sandboxRoot, "new.txt"):     "new evidence\n",
	} {
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	attachments, err := workspaceRootReportAttachments(context.Background(), sandboxRoot, members, workspaceRootBaseline{Version: workspaceRootBaselineVersion, Files: baselineFiles})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]reportAttachmentSource{
		"changed.txt": {root: sandboxRoot, name: "changed.txt"},
		"new.txt":     {root: sandboxRoot, name: "new.txt"},
	}
	if !reflect.DeepEqual(attachments, want) {
		t.Fatalf("workspace-root attachments = %#v, want %#v", attachments, want)
	}
}

func TestWorkspaceRootReportAttachmentsIncludeNonIgnoredNestedGitFiles(t *testing.T) {
	sandboxRoot := t.TempDir()
	repository := filepath.Join(sandboxRoot, "git-evidence")
	if err := os.MkdirAll(repository, 0o700); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repository, "init", "-q", "-b", "main")
	gitTest(t, repository, "config", "user.name", "Posse Test")
	gitTest(t, repository, "config", "user.email", "posse@example.test")
	if err := os.WriteFile(filepath.Join(repository, ".git", "info", "exclude"), []byte("ignored.txt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	deeper := filepath.Join(repository, "deeper")
	if err := os.MkdirAll(deeper, 0o700); err != nil {
		t.Fatal(err)
	}
	gitTest(t, deeper, "init", "-q", "-b", "main")
	gitTest(t, deeper, "config", "user.name", "Posse Test")
	gitTest(t, deeper, "config", "user.email", "posse@example.test")
	for name, contents := range map[string]string{"tracked.txt": "deep committed proof\n", "untracked.txt": "deep untracked evidence\n"} {
		if err := os.WriteFile(filepath.Join(deeper, name), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	gitTest(t, deeper, "add", "tracked.txt")
	gitTest(t, deeper, "commit", "-m", "deep evidence")
	for name, contents := range map[string]string{"proof.txt": "committed proof\n", "notes.txt": "untracked evidence\n", "ignored.txt": "ignored data\n"} {
		if err := os.WriteFile(filepath.Join(repository, name), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	gitTest(t, repository, "add", "proof.txt")
	gitTest(t, repository, "commit", "-m", "evidence")
	attachments, err := workspaceRootReportAttachments(context.Background(), sandboxRoot, map[string]bool{}, workspaceRootBaseline{Version: workspaceRootBaselineVersion, Files: map[string]workspaceRootFingerprint{}})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]reportAttachmentSource{
		"git-evidence/proof.txt":            {root: repository, name: "proof.txt"},
		"git-evidence/notes.txt":            {root: repository, name: "notes.txt"},
		"git-evidence/deeper/tracked.txt":   {root: deeper, name: "tracked.txt"},
		"git-evidence/deeper/untracked.txt": {root: deeper, name: "untracked.txt"},
	}
	if !reflect.DeepEqual(attachments, want) {
		t.Fatalf("nested Git attachments = %#v, want %#v", attachments, want)
	}
}

func TestWorkspaceRootBaselineUsesSandboxContentsAtAcquireAndRemainsHidden(t *testing.T) {
	home := t.TempDir()
	project := store.Project{Name: "stack", Kind: store.ProjectKindWorkspace, Root: filepath.Join(t.TempDir(), "project")}
	task := store.Task{Seq: 1, WorktreePath: filepath.Join(t.TempDir(), "sandbox")}
	for _, root := range []string{project.Root, task.WorktreePath, filepath.Join(task.WorktreePath, "backend")} {
		if err := os.MkdirAll(root, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	backend := filepath.Join(task.WorktreePath, "backend")
	gitTest(t, backend, "init", "-q", "-b", "main")
	gitTest(t, backend, "config", "user.name", "Posse Test")
	gitTest(t, backend, "config", "user.email", "posse@example.test")
	for _, root := range []string{project.Root, task.WorktreePath} {
		if err := os.WriteFile(filepath.Join(root, "workspace-note.txt"), []byte("acquired copy\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(backend, "member.txt"), []byte("member\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, backend, "add", "member.txt")
	gitTest(t, backend, "commit", "-m", "member baseline")
	memberBaseline := strings.TrimSpace(gitTest(t, backend, "rev-parse", "HEAD"))
	if err := writeWorkspaceRootBaseline(context.Background(), home, project, task, task.WorktreePath, []taskMember{{repoTarget: repoTarget{Name: "backend"}, Path: "backend"}}, "legacy"); err != nil {
		t.Fatal(err)
	}
	for _, root := range []string{project.Root, task.WorktreePath} {
		if err := os.WriteFile(filepath.Join(root, "workspace-note.txt"), []byte("same later update\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(project.Root, "root-evidence.txt"), []byte("same new evidence\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(task.WorktreePath, "root-evidence.txt"), []byte("same new evidence\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(task.WorktreePath, ".workspace-root-baseline.json"), []byte("evidence with an internal-looking name\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	baseline, err := readWorkspaceRootBaseline(home, project, task)
	if err != nil {
		t.Fatal(err)
	}
	if got := baseline.Members["backend"]; got != memberBaseline {
		t.Fatalf("Member acquisition baseline = %q, want %q", got, memberBaseline)
	}
	attachments, err := workspaceRootReportAttachments(context.Background(), task.WorktreePath, map[string]bool{"backend": true}, baseline)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]reportAttachmentSource{
		".workspace-root-baseline.json": {root: task.WorktreePath, name: ".workspace-root-baseline.json"},
		"root-evidence.txt":             {root: task.WorktreePath, name: "root-evidence.txt"},
		"workspace-note.txt":            {root: task.WorktreePath, name: "workspace-note.txt"},
	}
	if !reflect.DeepEqual(attachments, want) {
		t.Fatalf("attachments after live Project update = %#v, want %#v", attachments, want)
	}
	listed, err := reportAttachments(home, project, task)
	if err != nil || len(listed) != 0 {
		t.Fatalf("internal baseline appeared as a Report attachment: %#v, %v", listed, err)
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
