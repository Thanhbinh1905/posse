package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

func TestTaskPaneCwdOwnershipResolvesSymlinks(t *testing.T) {
	root := t.TempDir()
	sandbox := filepath.Join(root, "sandbox")
	if err := os.MkdirAll(filepath.Join(sandbox, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(root, "sandbox-alias")
	if err := os.Symlink(sandbox, alias); err != nil {
		t.Fatal(err)
	}
	project := store.Project{Name: "shop"}
	task := store.Task{Seq: 4, WorktreePath: sandbox, HerdrWorkspaceID: "w2", PaneLabel: "posse:shop:t4"}
	pane := herdr.Pane{PaneID: "w2:p1", WorkspaceID: "w2", TabID: "w2:t1", CWD: filepath.Join(alias, "nested")}
	if !ownsTaskPane(herdr.Snapshot{}, project, task, map[string]bool{"w2:t1": true}, pane) {
		t.Fatal("symlinked cwd inside the Task Sandbox was not recognized")
	}
	if ownsTaskPane(herdr.Snapshot{}, project, task, map[string]bool{"w2:t2": true}, pane) {
		t.Fatal("an unlabeled pane outside the Task's tab was claimed by its cwd")
	}
}

func TestTornDownForeignPaneCreatesNoticeWithoutBlockingProject(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	home := filepath.Join(root, "posse")
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	project, err := db.CreateProject(ctx, "shop", repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	label := "posse:shop:t1"
	taskID, err := db.CreateTask(ctx, project.ID, store.Task{Seq: 1, Type: "research", Title: "Torn down", MergeMode: "local", HerdrWorkspaceID: "w2", PaneID: "w2:p1", PaneLabel: label})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE tasks SET state='torn-down' WHERE id=?`, taskID); err != nil {
		t.Fatal(err)
	}
	fake := herdr.NewFake()
	fake.SnapshotValue = herdr.Snapshot{
		Panes:  []herdr.Pane{{PaneID: "w3:p9", WorkspaceID: "w3", Label: label, Agent: "claude", CWD: repo}},
		Agents: []herdr.Agent{{Name: "other-agent", PaneID: "w3:p9"}},
	}
	service := testService(home, fake)
	if _, err := service.prepareProject(ctx, db, project); err != nil {
		t.Fatalf("foreign pane Notice blocked Project reconciliation: %v", err)
	}
	notices, err := db.Notices(ctx, project.ID, false)
	if err != nil || len(notices) != 1 || notices[0].Kind != "teardown_incomplete" {
		t.Fatalf("teardown did not leave one teardown_incomplete Notice: %#v, %v", notices, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}
