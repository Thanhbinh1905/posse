//go:build e2e

package e2e

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

func TestSendRestoresLostWorkerPaneLabel(t *testing.T) {
	f := newWorkerTabsFixture(t)
	task := f.start(t, "t1", "Lost Worker label", "lost-worker-label")
	if _, err := f.client.Call(context.Background(), "pane.rename", map[string]any{"pane_id": task.PaneID, "label": ""}); err != nil {
		t.Fatal(err)
	}
	command := exec.Command(f.binary, "send", "t1", "Please continue")
	command.Dir, command.Env = f.repo, f.leadEnv
	output, err := command.CombinedOutput()
	if err != nil || !strings.Contains(string(output), "state: delivered") {
		t.Fatalf("posse send after label loss = %v, %s", err, output)
	}
	if got := paneLabel(f.snapshot(t), task.PaneID); got != task.PaneLabel {
		t.Fatalf("Worker label = %q, want %q", got, task.PaneLabel)
	}
}

func TestMissingWorkerPaneRaisesOneQueuedMessageNotice(t *testing.T) {
	f := newWorkerTabsFixture(t)
	runPosse(t, f.binary, f.repo, f.leadEnv, "config", "set", "stall_after", "4s")
	missing := f.start(t, "t1", "Missing Worker pane", "missing-worker-pane")
	busy := f.start(t, "t2", "Busy Worker", "busy-worker")
	focused := f.start(t, "t3", "Focused Worker", "focused-worker")
	if _, err := f.client.Run(context.Background(), "pane", "report-agent", busy.PaneID, "--source", "posse.fake", "--agent", "claude", "--state", "working"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.client.Call(context.Background(), "pane.focus", map[string]any{"pane_id": focused.PaneID}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.client.Call(context.Background(), "pane.close", map[string]any{"pane_id": missing.PaneID}); err != nil {
		t.Fatal(err)
	}
	runPosse(t, f.binary, f.repo, f.leadEnv, "send", "t1", "Please continue")
	db, err := store.Open(f.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, task := range []store.Task{busy, focused} {
		if _, err := db.QueueMessage(context.Background(), task.ID, "Please continue", true); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`UPDATE messages SET created_at=created_at-? WHERE task_id IN (?,?,?)`, (time.Minute).Milliseconds(), missing.ID, busy.ID, focused.ID); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		runWatchPass(t, f.binary, f.repo, f.leadEnv)
	}
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM inbox WHERE task_id=? AND kind='task_stuck' AND json_extract(data_json,'$.posture')='message_delivery'`, missing.ID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("queued message Notices = %d, want one", count)
	}
	for _, task := range []store.Task{busy, focused} {
		if err := db.QueryRow(`SELECT COUNT(*) FROM inbox WHERE task_id=? AND kind='task_stuck' AND json_extract(data_json,'$.posture')='message_delivery'`, task.ID).Scan(&count); err != nil || count != 0 {
			t.Fatalf("%s queued message Notices = %d, %v; want none", task.ShortName, count, err)
		}
	}
	var summary string
	if err := db.QueryRow(`SELECT summary FROM inbox WHERE task_id=? AND json_extract(data_json,'$.posture')='message_delivery'`, missing.ID).Scan(&summary); err != nil || !strings.Contains(summary, "Worker pane is missing") {
		t.Fatalf("queued message Notice = %q, %v", summary, err)
	}
	t.Logf("queued message Notice: %s", summary)
}

func paneLabel(snapshot herdr.Snapshot, paneID string) string {
	for _, pane := range snapshot.Panes {
		if pane.PaneID == paneID {
			return pane.Label
		}
	}
	return ""
}

func paneTokens(snapshot herdr.Snapshot, paneID string) map[string]string {
	for _, pane := range snapshot.Panes {
		if pane.PaneID == paneID {
			return pane.Tokens
		}
	}
	return nil
}
