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

func TestWorkerPaneLabelRecoveryOnRelaunchAndSend(t *testing.T) {
	f := newWorkerTabsFixture(t)
	task := f.start(t, "t1", "Lost Worker label", "lost-worker-label")
	if _, err := f.client.Call(context.Background(), "pane.rename", map[string]any{"pane_id": task.PaneID, "label": ""}); err != nil {
		t.Fatal(err)
	}
	runPosse(t, f.binary, f.repo, f.leadEnv, "relaunch", "t1")
	relaunchedPane, found := paneWithToken(f.snapshot(t), "posse_task_identity", task.ContainmentMarker)
	if !found || relaunchedPane.Label != task.PaneLabel {
		t.Fatalf("Worker pane after relaunch = %#v, found=%t; want label %q", relaunchedPane, found, task.PaneLabel)
	}
	if _, err := f.client.Call(context.Background(), "pane.rename", map[string]any{"pane_id": relaunchedPane.PaneID, "label": ""}); err != nil {
		t.Fatal(err)
	}
	command := exec.Command(f.binary, "send", "t1", "Please continue")
	command.Dir, command.Env = f.repo, f.leadEnv
	output, err := command.CombinedOutput()
	if err != nil || !strings.Contains(string(output), "state: delivered") {
		t.Fatalf("posse send after label loss = %v, %s", err, output)
	}
	recoveredPane, found := paneWithToken(f.snapshot(t), "posse_task_identity", task.ContainmentMarker)
	if !found || recoveredPane.Label != task.PaneLabel {
		t.Fatalf("Worker pane after send = %#v, found=%t; want label %q", recoveredPane, found, task.PaneLabel)
	}
}

func TestMissingWorkerPaneRaisesOneQueuedMessageNotice(t *testing.T) {
	f := newWorkerTabsFixtureWithManualWatchOwner(t)
	runPosse(t, f.binary, f.repo, f.leadEnv, "config", "set", "stall_after", "4s")
	missing := f.start(t, "t1", "Missing Worker pane", "missing-worker-pane")
	busy := f.start(t, "t2", "Busy Worker", "busy-worker")
	focused := f.start(t, "t3", "Focused Worker", "focused-worker")
	delivering := f.start(t, "t4", "Delivering Worker", "delivering-worker")
	if _, err := f.client.Run(context.Background(), "pane", "report-agent", busy.PaneID, "--source", "posse.fake", "--agent", "claude", "--state", "working"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.client.Run(context.Background(), "pane", "report-agent", delivering.PaneID, "--source", "posse.fake", "--agent", "claude", "--state", "idle"); err != nil {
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
	for _, body := range []string{"First overdue message", "Second overdue message"} {
		if _, err := db.QueueMessage(context.Background(), delivering.ID, body, true); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.QueueMessage(context.Background(), missing.ID, "A second queued message", true); err != nil {
		t.Fatal(err)
	}
	for _, task := range []store.Task{busy, focused} {
		if _, err := db.QueueMessage(context.Background(), task.ID, "Please continue", true); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`UPDATE messages SET created_at=created_at-? WHERE task_id IN (?,?,?,?)`, (time.Minute).Milliseconds(), missing.ID, busy.ID, focused.ID, delivering.ID); err != nil {
		t.Fatal(err)
	}
	runWatchPass(t, f.binary, f.repo, f.leadEnv)
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM inbox WHERE task_id=? AND kind='task_stuck' AND json_extract(data_json,'$.posture')='message_delivery'`, missing.ID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("queued message Notices for two waiting messages = %d, want one", count)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM inbox WHERE task_id=? AND kind='task_stuck' AND json_extract(data_json,'$.posture')='message_delivery'`, delivering.ID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("Notices after delivering the first of two waiting messages = %d, %v; want one", count, err)
	}
	var delivered int
	if err := db.QueryRow(`SELECT COUNT(*) FROM messages WHERE task_id=? AND status='delivered' AND body IN ('First overdue message','Second overdue message')`, delivering.ID).Scan(&delivered); err != nil || delivered == 0 {
		t.Fatalf("delivered messages after first Watch pass = %d, %v; want at least one", delivered, err)
	}
	if _, err := f.client.Run(context.Background(), "pane", "report-agent", delivering.PaneID, "--source", "posse.fake", "--agent", "claude", "--state", "idle"); err != nil {
		t.Fatal(err)
	}
	runWatchPass(t, f.binary, f.repo, f.leadEnv)
	if !waitForCondition(10*time.Second, func() bool {
		var delivered int
		return db.QueryRow(`SELECT COUNT(*) FROM messages WHERE task_id=? AND status='delivered' AND body IN ('First overdue message','Second overdue message')`, delivering.ID).Scan(&delivered) == nil && delivered == 2
	}) {
		t.Fatal("both messages from the original batch were not delivered")
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM inbox WHERE task_id=? AND kind='task_stuck' AND json_extract(data_json,'$.posture')='message_delivery'`, delivering.ID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("Notices after delivering the second message from the original batch = %d, %v; want one", count, err)
	}
	var firstNoticeAt int64
	if err := db.QueryRow(`SELECT MAX(created_at) FROM inbox WHERE task_id=? AND kind='task_stuck' AND json_extract(data_json,'$.posture')='message_delivery'`, missing.ID).Scan(&firstNoticeAt); err != nil {
		t.Fatal(err)
	}
	firstNoticeAt = time.Now().Add(-time.Minute).UnixMilli()
	if _, err := db.Exec(`UPDATE inbox SET created_at=? WHERE task_id=? AND kind='task_stuck' AND json_extract(data_json,'$.posture')='message_delivery'`, firstNoticeAt, missing.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE messages SET status='delivered',delivered_at=? WHERE task_id=? AND status='queued'`, time.Now().UnixMilli(), missing.ID); err != nil {
		t.Fatal(err)
	}
	laterID, err := db.QueueMessage(context.Background(), missing.ID, "A later queued message", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE messages SET created_at=? WHERE id=?`, firstNoticeAt+1, laterID); err != nil {
		t.Fatal(err)
	}
	runWatchPass(t, f.binary, f.repo, f.leadEnv)
	if err := db.QueryRow(`SELECT COUNT(*) FROM inbox WHERE task_id=? AND kind='task_stuck' AND json_extract(data_json,'$.posture')='message_delivery'`, missing.ID).Scan(&count); err != nil || count != 2 {
		t.Fatalf("Notices after a later overdue message = %d, %v; want two", count, err)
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

func paneWithToken(snapshot herdr.Snapshot, key, value string) (herdr.Pane, bool) {
	for _, pane := range snapshot.Panes {
		if pane.Tokens[key] == value {
			return pane, true
		}
	}
	return herdr.Pane{}, false
}

func paneTokens(snapshot herdr.Snapshot, paneID string) map[string]string {
	for _, pane := range snapshot.Panes {
		if pane.PaneID == paneID {
			return pane.Tokens
		}
	}
	return nil
}
