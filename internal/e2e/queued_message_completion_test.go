//go:build e2e

package e2e

import (
	"context"
	"os/exec"
	"strconv"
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
	relaunchedPane, found := findPane(f.snapshot(t), "", task.ContainmentMarker)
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
	recoveredPane, found := findPane(f.snapshot(t), "", task.ContainmentMarker)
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
	notices := func(taskID int64) int {
		t.Helper()
		var count int
		if err := db.QueryRow(`SELECT COUNT(*) FROM inbox WHERE task_id=? AND kind='task_stuck' AND json_extract(data_json,'$.posture')='message_delivery'`, taskID).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	runWatchPass(t, f.binary, f.repo, f.leadEnv)
	if count := notices(delivering.ID); count != 1 {
		t.Fatalf("Notices after delivering the first of two waiting messages = %d, want one", count)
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
	if count := notices(missing.ID); count != 1 {
		t.Fatalf("queued message Notices for two waiting messages = %d, want one", count)
	}
	if count := notices(delivering.ID); count != 1 {
		t.Fatalf("Notices after delivering the batch = %d, want one", count)
	}
	if count := notices(busy.ID) + notices(focused.ID); count != 0 {
		t.Fatalf("busy and focused queued message Notices = %d; want none", count)
	}
	var summary string
	if err := db.QueryRow(`SELECT summary FROM inbox WHERE task_id=? AND json_extract(data_json,'$.posture')='message_delivery'`, missing.ID).Scan(&summary); err != nil || !strings.Contains(summary, "Worker pane is missing") {
		t.Fatalf("queued message Notice = %q, %v", summary, err)
	}
	t.Logf("queued message Notice: %s", summary)
}

func TestAnswerReachesWorkingWorkerAndDeliveredMessageIsNotStuck(t *testing.T) {
	t.Parallel()
	f := newContractFixture(t, "local")
	stopBackgroundWatch(t, f.prLifecycleFixture)
	f.ok(t, f.repo, f.env, "config", "set", "stall_after", "4s")
	task := f.start(t, "t1", "change", "")
	report := func(state string) {
		t.Helper()
		cmd := exec.Command("herdr", "pane", "report-agent", task.Pane, "--source", "posse.fake", "--agent", "claude", "--state", state)
		cmd.Env = f.env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("report %s: %v\n%s", state, err, out)
		}
	}
	status := func(like string) (got string) {
		t.Helper()
		f.withDB(t, func(db *store.DB, _ store.Project) {
			if err := db.QueryRowContext(context.Background(), `SELECT status FROM messages WHERE body LIKE ?`, like).Scan(&got); err != nil {
				t.Fatal(err)
			}
		})
		return got
	}
	report("working")
	f.ok(t, task.Worktree, f.workerEnv(t, task), "signal", "ask", "Which file?")
	report("working")
	f.ok(t, f.repo, f.leadEnv, "decide", strconv.FormatInt(f.pendingDecision(t, "question").ID, 10), "answer.txt")
	runWatchPass(t, f.binary, f.repo, f.leadEnv)
	if got := status("Answer to your question%"); got != "delivered" {
		t.Errorf("answer to a working Worker is %q after a pass, want delivered", got)
	}
	f.withDB(t, func(db *store.DB, project store.Project) {
		if _, err := db.ExecContext(context.Background(), `INSERT INTO messages(task_id,body,created_at,status,wait_for_idle) SELECT id,'Overdue',?,'queued',1 FROM tasks WHERE project_id=? AND seq=1`, time.Now().Add(-time.Minute).UnixMilli(), project.ID); err != nil {
			t.Fatal(err)
		}
	})
	report("idle")
	runWatchPass(t, f.binary, f.repo, f.leadEnv)
	f.withDB(t, func(db *store.DB, _ store.Project) {
		var notices int
		if err := db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM inbox WHERE json_extract(data_json,'$.posture')='message_delivery'`).Scan(&notices); err != nil {
			t.Fatal(err)
		}
		if got := status("Overdue"); got != "delivered" || notices != 0 {
			t.Errorf("overdue message is %q with %d task_stuck Notices, want delivered with none", got, notices)
		}
	})
}

func findPane(snapshot herdr.Snapshot, paneID, marker string) (herdr.Pane, bool) {
	for _, pane := range snapshot.Panes {
		if pane.PaneID == paneID || marker != "" && pane.Tokens["posse_task_identity"] == marker {
			return pane, true
		}
	}
	return herdr.Pane{}, false
}
