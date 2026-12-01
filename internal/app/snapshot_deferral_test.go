package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

func TestConfinedDatabaseMutationMarksItsSnapshotsStale(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	project, err := db.CreateProject(ctx, "shop", filepath.Join(home, "repo"), "main")
	if err != nil {
		t.Fatal(err)
	}
	taskID, err := db.CreateTask(ctx, project.ID, store.Task{Seq: 1, Type: "change", Title: "before"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	t.Setenv("POSSE_LANDLOCK_CONFINE", home)
	service := testService(home, herdr.NewFake())
	db, _, err = service.openDB()
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateTaskContainment(ctx, taskID, "marker", "", "after"); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Unsetenv("POSSE_LANDLOCK_CONFINE"); err != nil {
		t.Fatal(err)
	}

	db, err = store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if count, err := db.StaleSnapshotCount(ctx, project.ID); err != nil || count == 0 {
		t.Fatalf("stale snapshots after confined database mutation = %d, %v; want stale", count, err)
	}
	if _, err := db.RebuildFromSnapshots(ctx, home); err == nil {
		t.Fatal("rebuild accepted snapshots after a confined database mutation")
	}
	if err := db.PersistStaleSnapshots(ctx, 0); err != nil {
		t.Fatalf("refresh stale snapshots: %v", err)
	}
	if count, err := db.StaleSnapshotCount(ctx, project.ID); err != nil || count != 0 {
		t.Fatalf("stale snapshots after refresh = %d, %v; want none", count, err)
	}
	data, err := os.ReadFile(db.TaskSnapshotPath(project.Name, 1))
	if err != nil {
		t.Fatal(err)
	}
	var snapshot store.TaskSnapshot
	if _, err := toml.Decode(string(data), &snapshot); err != nil {
		t.Fatal(err)
	}
	if snapshot.Task.ContainmentMarker != "after" {
		t.Fatalf("refreshed Task snapshot containment marker = %q, want after", snapshot.Task.ContainmentMarker)
	}
}

// Every confined command opens the database. A refresh of every snapshot after
// each one held the snapshot lock long enough to time out the Skill hook.
func TestConfinedOpenDBLeavesUnchangedSnapshotsFresh(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	project, err := db.CreateProject(ctx, "shop", filepath.Join(home, "repo"), "main")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateTask(ctx, project.ID, store.Task{Seq: 1, Type: "change", Title: "unchanged"}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("POSSE_LANDLOCK_CONFINE", home)
	db, _, err = testService(home, herdr.NewFake()).openDB()
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Unsetenv("POSSE_LANDLOCK_CONFINE"); err != nil {
		t.Fatal(err)
	}
	db, err = store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if count, err := db.StaleSnapshotCount(ctx, project.ID); err != nil || count != 0 {
		t.Fatalf("stale snapshots after a confined command changed nothing = %d, %v; want none", count, err)
	}
}
