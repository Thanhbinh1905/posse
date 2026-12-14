package runtime

import (
	"context"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

// Fixtures describe native hook state alongside pane liveness.
func recordHookSnapshot(t *testing.T, db *store.DB, projectID int64, snapshot herdr.Snapshot) {
	t.Helper()
	tasks, err := db.LiveTasks(context.Background(), projectID)
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range tasks {
		pane, found := findPane(snapshot.Panes, task.PaneID, task.PaneLabel)
		if !found {
			continue
		}
		kind := map[string]string{"working": "turn_start", "idle": "turn_end", "done": "turn_end", "blocked": "approval_wait"}[pane.AgentStatus]
		status := map[string]string{"turn_start": "working", "turn_end": "idle", "approval_wait": "waiting"}[kind]
		if kind == "" || status == task.AgentStatus {
			continue
		}
		if err := db.RecordHarnessEvent(context.Background(), "pi", kind, kind, "", "", "", task.PaneID, `{}`); err != nil {
			t.Fatal(err)
		}
	}
}

func reconcileHookSnapshot(t *testing.T, ctx context.Context, db *store.DB, projectID int64, snapshot herdr.Snapshot, now time.Time, idle ...time.Duration) ([]store.Notice, error) {
	recordHookSnapshot(t, db, projectID, snapshot)
	return ReconcileSnapshot(ctx, db, projectID, snapshot, now, idle...)
}

func runHookSnapshot(t *testing.T, ctx context.Context, db *store.DB, adapter *herdr.Fake, projectID int64, stall, idle time.Duration, now time.Time, progress ProgressSource, recorders ...func(context.Context, store.Task) error) (RunResult, error) {
	recordHookSnapshot(t, db, projectID, adapter.SnapshotValue)
	return Run(ctx, db, adapter, projectID, stall, idle, now, progress, recorders...)
}
