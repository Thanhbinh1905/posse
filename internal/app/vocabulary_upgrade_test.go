package app

import (
	"context"
	"testing"

	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

func TestUpgradeRemovesOnlyRecordedLegacyWatchPane(t *testing.T) {
	db, project, home := newWatchTestProject(t)
	defer db.Close()
	ctx := context.Background()
	if err := db.SetWatchRecovery(ctx, project.ID, store.WatchRecovery{PaneID: "legacy:p1"}); err != nil {
		t.Fatal(err)
	}
	legacy := herdr.Pane{PaneID: "legacy:p1", TabID: "legacy:t1", WorkspaceID: project.HerdrWorkspaceID, Label: "posse:" + project.Name + ":lookout"}
	foreign := herdr.Pane{PaneID: "foreign:p1", TabID: "foreign:t1", WorkspaceID: "unrelated", Label: legacy.Label}
	fake := herdr.NewFake()
	snapshot := herdr.Snapshot{Panes: []herdr.Pane{legacy, foreign}}
	fake.SnapshotValue = snapshot
	service := testService(home, fake)
	if err := service.cleanupLegacyWatchTabs(ctx, db, project, snapshot); err != nil {
		t.Fatal(err)
	}
	closed, created := false, false
	for _, call := range fake.Calls {
		if call.Method == "tab.close" {
			if call.Params["tab_id"] != legacy.TabID {
				t.Fatalf("upgrade closed an unrelated pane: %#v", call)
			}
			closed = true
		}
		if call.Method == "tab.create" && call.Params["label"] == watchTabLabel(project) {
			created = true
		}
	}
	if !closed || created {
		t.Fatalf("upgrade did not remove only the recorded observer without creating a visible Watch: %#v", fake.Calls)
	}
}

func TestUpgradePreservesAgentOccupyingFormerWatchPane(t *testing.T) {
	db, project, home := newWatchTestProject(t)
	defer db.Close()
	ctx := context.Background()
	if err := db.SetWatchRecovery(ctx, project.ID, store.WatchRecovery{PaneID: "legacy:p1"}); err != nil {
		t.Fatal(err)
	}
	fake := herdr.NewFake()
	snapshot := herdr.Snapshot{Panes: []herdr.Pane{{PaneID: "legacy:p1", TabID: "legacy:t1", WorkspaceID: project.HerdrWorkspaceID, Label: "posse:" + project.Name + ":lookout", Agent: "pi"}}}
	if err := testService(home, fake).cleanupLegacyWatchTabs(ctx, db, project, snapshot); err == nil {
		t.Fatal("upgrade accepted an agent replacing the old observer")
	}
	if len(fake.Calls) != 0 {
		t.Fatalf("upgrade touched the replacement agent: %#v", fake.Calls)
	}
}
