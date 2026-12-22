//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

func TestCodexHookReviewWaitIsVisible(t *testing.T) {
	f := newContractFixture(t, "local")
	f.ok(t, f.repo, f.leadEnv, "config", "set", "profiles.author.harness", "codex", "--user-approved", "Use Codex in this isolated contract fixture")
	f.ok(t, f.repo, f.leadEnv, "config", "set", "profiles.author.model", "model-a", "--user-approved", "Use Codex in this isolated contract fixture")
	contractWrite(t, filepath.Join(f.root, "bin", "codex"), `#!/bin/sh
set -eu
herdr pane report-agent "$HERDR_PANE_ID" --source posse.fake --agent codex --state working >/dev/null
printf '\033[2J\033[HWorking\n'
env > "$POSSE_TEST_ROOT/env-$HERDR_PANE_ID.pending"
mv "$POSSE_TEST_ROOT/env-$HERDR_PANE_ID.pending" "$POSSE_TEST_ROOT/env-$HERDR_PANE_ID"
while IFS= read -r line; do
  case "$line" in
    show-review) printf '\033[2J\033[HHooks need review\n' ;;
    resolve-review) printf '\033[2J\033[HWorking\n'; herdr pane report-agent "$HERDR_PANE_ID" --source posse.fake --agent codex --state working >/dev/null ;;
  esac
done
`, 0700)
	task := f.start(t, "t1", "change", "")
	workerEnv := f.workerEnv(t, task)
	client := &herdr.Client{Binary: "herdr", Env: append([]string(nil), f.env...)}
	readScreen := func() string {
		t.Helper()
		raw, err := client.Call(context.Background(), "pane.read", map[string]any{"pane_id": task.Pane, "source": "visible"})
		if err != nil {
			t.Fatal(err)
		}
		var screen struct {
			Read struct {
				Text string `json:"text"`
			} `json:"read"`
		}
		if err := json.Unmarshal(raw, &screen); err != nil {
			t.Fatal(err)
		}
		return screen.Read.Text
	}
	if !waitForCondition(5*time.Second, func() bool {
		return strings.Contains(strings.ToLower(readScreen()), "working")
	}) {
		t.Fatal("fake Codex pane did not reach its working state")
	}
	f.ok(t, task.Worktree, workerEnv, "_event", "codex", "UserPromptSubmit", `{}`)
	runWatchPass(t, f.binary, f.repo, f.leadEnv)
	status := f.ok(t, f.repo, f.leadEnv, "status", task.ID)
	if !strings.Contains(status, "agent: working") {
		t.Fatalf("before observation, status did not report the Worker working: %s", status)
	}
	if _, err := client.Call(context.Background(), "pane.send_text", map[string]any{"pane_id": task.Pane, "text": "show-review"}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Call(context.Background(), "pane.send_keys", map[string]any{"pane_id": task.Pane, "keys": []string{"enter"}}); err != nil {
		t.Fatal(err)
	}
	if !waitForCondition(5*time.Second, func() bool {
		return strings.Contains(strings.ToLower(readScreen()), "hooks need review")
	}) {
		t.Fatal("fake Codex pane did not show the hook trust screen")
	}
	runWatchPass(t, f.binary, f.repo, f.leadEnv)
	db, err := store.Open(f.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var approvals int
	if err := db.QueryRow(`SELECT COUNT(*) FROM events WHERE task_id=(SELECT id FROM tasks WHERE seq=1) AND kind='approval_wait'`).Scan(&approvals); err != nil {
		t.Fatal(err)
	}
	if approvals != 1 {
		rows, _ := db.Query(`SELECT id, source, data_json FROM events WHERE task_id=(SELECT id FROM tasks WHERE seq=1) AND kind='approval_wait' ORDER BY id`)
		var observed []string
		for rows.Next() {
			var id int64
			var source, data string
			_ = rows.Scan(&id, &source, &data)
			observed = append(observed, source+":"+data)
		}
		rows.Close()
		t.Fatalf("watch recorded %d approval_wait events, want 1: %v", approvals, observed)
	}
	if _, err := db.Exec(`UPDATE events SET received_at=received_at-60000 WHERE task_id=(SELECT id FROM tasks WHERE seq=1) AND kind='approval_wait'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE actions SET created_at=created_at-60000 WHERE task_id=(SELECT id FROM tasks WHERE seq=1) AND kind IN ('launch','relaunch')`); err != nil {
		t.Fatal(err)
	}
	runWatchPass(t, f.binary, f.repo, f.leadEnv)
	var summary string
	if err := db.QueryRow(`SELECT summary FROM inbox WHERE task_id=(SELECT id FROM tasks WHERE seq=1) AND kind='task_approval_wait'`).Scan(&summary); err != nil {
		t.Fatalf("watch did not raise task_approval_wait: %v", err)
	}
	if !strings.Contains(summary, "Codex hook review") || !strings.Contains(summary, task.Pane) {
		t.Fatalf("approval Notice does not identify the screen and pane: %s", summary)
	}
	if !strings.Contains(f.ok(t, f.repo, f.leadEnv, "status", task.ID), "agent: waiting") {
		t.Fatal("status did not report waiting for approval")
	}
	if !strings.Contains(strings.ToLower(readScreen()), "hooks need review") {
		t.Fatal("Posse dismissed or auto-trusted the Codex hook screen")
	}
	if _, err := client.Call(context.Background(), "pane.send_text", map[string]any{"pane_id": task.Pane, "text": "resolve-review"}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Call(context.Background(), "pane.send_keys", map[string]any{"pane_id": task.Pane, "keys": []string{"enter"}}); err != nil {
		t.Fatal(err)
	}
	if !waitForCondition(5*time.Second, func() bool {
		return !strings.Contains(strings.ToLower(readScreen()), "hooks need review")
	}) {
		t.Fatal("fake Codex pane did not leave the hook trust screen")
	}
	f.ok(t, task.Worktree, workerEnv, "_event", "codex", "UserPromptSubmit", `{}`)
	if !strings.Contains(f.ok(t, f.repo, f.leadEnv, "status", task.ID), "agent: working") {
		t.Fatal("status did not return to working after the hook screen disappeared")
	}
}
