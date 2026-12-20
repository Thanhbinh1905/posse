package runtime

import (
	"context"
	"github.com/thanhbinh1905/posse/internal/store"
	"path/filepath"
	"testing"
)

func createWorkingTask(t *testing.T) (*store.DB, store.Project, store.Task) {
	t.Helper()
	db, err := store.OpenAt(filepath.Join(t.TempDir(), "posse.db"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	project, err := db.CreateProject(ctx, "shop", filepath.Join(t.TempDir(), "repo"), "main")
	if err != nil {
		t.Fatal(err)
	}
	task := store.Task{Seq: 1, Type: "change", Title: "Fix issue", MergeMode: "local", WorktreePath: filepath.Join(t.TempDir(), "worktree"), PaneID: "w1:p1", PaneLabel: "posse:shop:t1", HerdrWorkspaceID: "w1", AutonomyReview: "ask", AutonomyMerge: "ask"}
	id, err := db.CreateTask(ctx, project.ID, task)
	if err != nil {
		t.Fatal(err)
	}
	if err := declareForTest(ctx, db, id, "working"); err != nil {
		t.Fatal(err)
	}
	task.ID = id
	task.ProjectID = project.ID
	task.State = store.StateActive
	return db, project, task
}
