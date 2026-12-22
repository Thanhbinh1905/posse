//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/store"
)

func withoutEnvironment(env []string, key string) []string {
	filtered := make([]string, 0, len(env))
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		if name != key {
			filtered = append(filtered, entry)
		}
	}
	return filtered
}

func TestWorkerMessageWithUnsetPosseHomeUsesHomePointer(t *testing.T) {
	f := newWorkerTabsFixtureWithOptions(t, workerTabsOptions{symlinkHome: true})
	f.leadEnv = setEnv(f.leadEnv, "POSSE_TEST_CONFINE", "1")
	task := f.start(t, "t1", "Home pointer delivery", "home-pointer-delivery")
	if _, err := f.client.Run(context.Background(), "pane", "report-agent", task.PaneID, "--source", "posse.fake", "--agent", "claude", "--state", "idle"); err != nil {
		t.Fatal(err)
	}
	xdg := envValue(f.env, "XDG_CONFIG_HOME")
	pointer := filepath.Join(xdg, "posse", "home")
	if err := os.MkdirAll(filepath.Dir(pointer), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pointer, []byte(f.home+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.leadEnv = withoutEnvironment(f.leadEnv, "POSSE_HOME")
	runPosse(t, f.binary, f.repo, f.leadEnv, "relaunch", "t1")
	if !workerNoNewPrivs(f, f.task(t, "t1").PaneID) {
		t.Fatal("Worker after relaunch lacks NoNewPrivs=1")
	}
	output, err := runPosseAllowFailure(f, f.repo, f.leadEnv, "send", "t1", "Continue without POSSE_HOME")
	if err != nil || !strings.Contains(output, "state: delivered") {
		t.Fatalf("posse send with unset POSSE_HOME = %v, %s", err, output)
	}
	db, err := store.OpenReadOnly(f.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var status string
	if err := db.QueryRowContext(context.Background(), `SELECT status FROM messages WHERE task_id=? AND body=?`, task.ID, "Continue without POSSE_HOME").Scan(&status); err != nil || status != "delivered" {
		t.Fatalf("message status = %q, %v; want delivered", status, err)
	}
	var notices int
	if err := db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM inbox WHERE project_id=? AND kind='recovery'`, f.projectID).Scan(&notices); err != nil || notices != 0 {
		t.Fatalf("recovery Notices = %d, %v; want none", notices, err)
	}
	f.leadEnv = setEnv(f.leadEnv, "POSSE_HOME", f.home)
	output, err = runPosseAllowFailure(f, f.repo, f.leadEnv, "send", "t1", "Continue with POSSE_HOME")
	if err != nil || !strings.Contains(output, "state: delivered") {
		t.Fatalf("posse send with POSSE_HOME set = %v, %s", err, output)
	}
}

func TestUnconfinedWorkerMessageWaitsForRelaunch(t *testing.T) {
	f := newWorkerTabsFixture(t)
	f.leadEnv = setEnv(f.leadEnv, "POSSE_TEST_CONFINE", "1")
	task := f.start(t, "t1", "Unconfined recovery", "unconfined-recovery")
	f.exitWorker(t, "t1")
	_ = os.Remove(filepath.Join(task.WorktreePath, ".posse-e2e-agent-exit"))
	command := "env -i PATH=" + filepath.Join(f.root, "bin") + ":/usr/bin:/bin POSSE_TASK_ID=" + task.ContainmentMarker + " HERDR_ENV=1 HERDR_PANE_ID=" + task.PaneID + " HERDR_SOCKET_PATH=" + envValue(f.env, "HERDR_SOCKET_PATH") + " POSSE_TEST_ROOT=" + f.root + " POSSE_E2E_WORKTREES=" + filepath.Join(f.root, "posse") + " " + filepath.Join(f.root, "bin", "claude")
	if _, err := f.client.Call(context.Background(), "pane.send_input", map[string]any{"pane_id": task.PaneID, "text": command, "keys": []string{"enter"}}); err != nil {
		t.Fatal(err)
	}
	if !waitForCondition(10*time.Second, func() bool {
		for _, pane := range f.snapshot(t).Panes {
			if pane.PaneID == task.PaneID {
				return pane.Agent == "claude" && pane.AgentStatus == "idle"
			}
		}
		return false
	}) {
		t.Fatal("manual harness did not start")
	}
	body := "Handle this after relaunch"
	output, err := runPosseAllowFailure(f, f.repo, f.leadEnv, "send", "t1", body)
	if err != nil || !strings.Contains(output, "state: queued") {
		t.Fatalf("message was not queued: %v\n%s", err, output)
	}
	db, err := store.OpenReadOnly(f.home)
	if err != nil {
		t.Fatal(err)
	}
	var count int
	var summary string
	err = db.QueryRowContext(context.Background(), `SELECT COUNT(*), COALESCE(MAX(summary),'') FROM inbox WHERE project_id=? AND kind='recovery'`, f.projectID).Scan(&count, &summary)
	if err != nil || count != 1 || !strings.Contains(summary, "posse relaunch t1") {
		t.Fatalf("unconfined Worker Notice = %d, %q, %v", count, summary, err)
	}
	runPosse(t, f.binary, f.repo, f.leadEnv, "relaunch", "t1")
	runPosse(t, f.binary, f.repo, f.leadEnv, "status")
	if !waitForCondition(20*time.Second, func() bool {
		db, err := store.OpenReadOnly(f.home)
		if err != nil {
			return false
		}
		defer db.Close()
		var count int
		var status string
		return db.QueryRowContext(context.Background(), `SELECT COUNT(*), MAX(status) FROM messages WHERE task_id=? AND body=?`, task.ID, body).Scan(&count, &status) == nil && count == 1 && status == "delivered"
	}) {
		t.Fatal("queued message was not delivered after the confined relaunch")
	}
	if !workerNoNewPrivs(f, f.task(t, "t1").PaneID) {
		t.Fatal("relaunched harness lacks NoNewPrivs=1")
	}
	if !strings.Contains(runPosse(t, f.binary, f.repo, f.leadEnv, "send", "t1", "Check the confined process files"), "delivered") {
		t.Fatal("Lead send did not read the confined Worker process files")
	}
}
func TestUnconfinedOpenCodeWorkerIsNotHeldOrRelaunched(t *testing.T) {
	f := newWorkerTabsFixture(t)
	f.leadEnv = setEnv(f.leadEnv, "POSSE_TEST_CONFINE", "1")
	if err := os.Symlink("claude", filepath.Join(f.root, "bin", "opencode")); err != nil {
		t.Fatal(err)
	}
	runPosse(t, f.binary, f.repo, f.leadEnv, "config", "set", "profiles.deep.harness", "opencode", "--user-approved", "Use OpenCode for this confinement E2E")
	task := f.start(t, "t1", "Unconfined OpenCode", "unconfined-opencode")
	if _, err := f.client.Run(context.Background(), "pane", "report-agent", task.PaneID, "--source", "posse.fake", "--agent", "opencode", "--state", "idle", "--agent-session-id", "fixture-session"); err != nil {
		t.Fatal(err)
	}
	body := "OpenCode should receive this"
	output, _ := runPosseAllowFailure(f, f.repo, f.leadEnv, "send", "t1", body)
	if strings.Contains(output, `"code":"message_not_ready"`) {
		t.Fatalf("OpenCode message was blocked as unconfined: %s", output)
	}
	db, err := store.OpenReadOnly(f.home)
	if err != nil {
		t.Fatal(err)
	}
	var status string
	err = db.QueryRowContext(context.Background(), `SELECT status FROM messages WHERE task_id=? AND body=?`, task.ID, body).Scan(&status)
	if closeErr := db.Close(); err == nil {
		err = closeErr
	}
	if err != nil || status != "submitting" && status != "delivered" {
		t.Fatalf("OpenCode message state = %q, %v; want submission to proceed", status, err)
	}
	runPosse(t, f.binary, f.repo, f.leadEnv, "up", "--instructions")
	restored := f.task(t, "t1")
	if restored.Launches != task.Launches || restored.PaneID != task.PaneID {
		t.Fatalf("restore relaunched unconfined OpenCode: before=%#v after=%#v", task, restored)
	}
}

func workerNoNewPrivs(f *workerTabsFixture, paneID string) bool {
	raw, _ := f.client.Call(context.Background(), "pane.process_info", map[string]any{"pane_id": paneID})
	var info struct {
		ProcessInfo struct {
			ForegroundProcesses []struct {
				PID int `json:"pid"`
			} `json:"foreground_processes"`
		} `json:"process_info"`
	}
	if json.Unmarshal(raw, &info) != nil || len(info.ProcessInfo.ForegroundProcesses) == 0 {
		return false
	}
	status, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(info.ProcessInfo.ForegroundProcesses[0].PID), "status"))
	return err == nil && strings.Contains(string(status), "NoNewPrivs:\t1")
}
