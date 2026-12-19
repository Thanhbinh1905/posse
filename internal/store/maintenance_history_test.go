package store

import (
	"context"
	"path/filepath"
	"testing"
)

// maintenanceHistoryFixture holds a Project whose torn-down history carries
// every Notice kind that per-command maintenance looks up, beside one live
// Task of each kind that must still be found.
type maintenanceHistoryFixture struct {
	db                 *DB
	project            Project
	mergeReadyNotice   int64
	reviewCapNotice    int64
	workerExitedNotice int64
	merged, spawning   int64
}

func newMaintenanceHistoryFixture(t *testing.T) maintenanceHistoryFixture {
	t.Helper()
	ctx := context.Background()
	db, err := OpenAt(filepath.Join(t.TempDir(), "posse.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	project, err := db.CreateProject(ctx, "shop", t.TempDir(), "main")
	if err != nil {
		t.Fatal(err)
	}
	f := maintenanceHistoryFixture{db: db, project: project}
	create := func(seq int, state State, label string) int64 {
		t.Helper()
		id, err := db.CreateTask(ctx, project.ID, Task{Seq: seq, Type: "change", Title: "history", MergeMode: "pr", PaneLabel: label})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE tasks SET launches=1 WHERE id=?`, id); err != nil {
			t.Fatal(err)
		}
		if err := declareForTest(ctx, db, id, string(state)); err != nil {
			t.Fatal(err)
		}
		return id
	}
	notice := func(taskID int64, kind string) int64 {
		t.Helper()
		id, err := db.CreateNotice(ctx, Notice{ProjectID: project.ID, TaskID: taskID, Kind: kind, Summary: kind, DataJSON: `{"task_launches":1}`})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	for seq := 1; seq <= 40; seq++ {
		id := create(seq, StateTornDown, "posse:shop:history")
		for _, kind := range []string{"merge_ready", "review_cap_reached", "worker_exited", "task_done"} {
			notice(id, kind)
		}
	}
	done := create(100, StateDone, "posse:shop:t100")
	f.mergeReadyNotice = notice(done, "merge_ready")
	if _, err := db.ExecContext(ctx, `UPDATE tasks SET autonomy_land='auto',plan_revision=1,plan_json=? WHERE id=?`, `{"grants":[{"name":"autonomy.merge","value":"ask","source":"brief: brief.md"}]}`, done); err != nil {
		t.Fatal(err)
	}
	f.workerExitedNotice = notice(done, "worker_exited")
	f.reviewCapNotice = notice(create(101, StateWorking, ""), "review_cap_reached")
	f.merged = create(102, StateMerged, "posse:shop:t102")
	f.spawning = create(103, StateSpawning, "")
	// A long-running Project has evaluated all of these for Decisions.
	return f
}

func TestMaintenanceTaskLookupsReturnOnlyMatchingTasks(t *testing.T) {
	ctx := context.Background()
	f := newMaintenanceHistoryFixture(t)

	active, err := f.db.TasksInState(ctx, f.project.ID, StateActive)
	if err != nil || len(active) != 4 || active[2].ID != f.merged || active[3].ID != f.spawning {
		t.Fatalf("active Tasks = %#v, %v; want the 4 live Tasks ending with %d and %d", active, err, f.merged, f.spawning)
	}

	tasks, err := f.db.TasksWithPaneLabels(ctx, f.project.ID, []string{"posse:shop:t102", "posse:other:t1"})
	if err != nil || len(tasks) != 1 || tasks[0].ID != f.merged {
		t.Fatalf("Tasks with live pane labels = %#v, %v; want merged Task %d", tasks, err, f.merged)
	}
	// Torn-down Tasks keep their label; a live pane carrying it still matches.
	tasks, err = f.db.TasksWithPaneLabels(ctx, f.project.ID, []string{"posse:shop:history"})
	if err != nil || len(tasks) != 40 {
		t.Fatalf("Tasks with a torn-down label = %d, %v; want 40", len(tasks), err)
	}
	if tasks, err := f.db.TasksWithPaneLabels(ctx, f.project.ID, nil); err != nil || len(tasks) != 0 {
		t.Fatalf("Tasks without live labels = %#v, %v", tasks, err)
	}

	open, err := f.db.OpenNoticeCount(ctx, f.project.ID)
	if err != nil {
		t.Fatal(err)
	}
	notices, err := f.db.Notices(ctx, f.project.ID, true)
	if err != nil || open != int64(len(notices)) || open == 0 {
		t.Fatalf("open Notice count = %d, open Notices = %d, %v", open, len(notices), err)
	}
}
