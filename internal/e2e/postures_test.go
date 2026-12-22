//go:build e2e

package e2e

import (
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/store"
)

// Each posture raises one Notice through the daemon, from native harness
// events sent with `posse _event`, and a long idle run raises none.
func TestPostureNotices(t *testing.T) {
	f := newContractFixture(t, "local")
	for _, setting := range [][2]string{{"stall_after", "4s"}, {"idle_after", "2s"}} {
		f.ok(t, f.repo, f.env, "config", "set", setting[0], setting[1])
	}
	db, err := store.Open(f.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	count := func(task contractTask, kind string) int {
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM inbox n JOIN tasks t ON t.id=n.task_id WHERE 't'||t.seq=? AND n.kind=?`, task.ID, kind).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	hook := func(task contractTask, source, name, payload string) {
		t.Helper()
		f.ok(t, task.Worktree, f.workerEnv(t, task), "_event", source, name, payload)
	}
	backdate := func(task contractTask, by time.Duration) {
		t.Helper()
		for _, statement := range []string{
			`UPDATE events SET received_at=received_at-? WHERE task_id=(SELECT id FROM tasks WHERE 't'||seq=?)`,
			`UPDATE tasks SET last_progress_at=last_progress_at-? WHERE 't'||seq=?`,
			`UPDATE actions SET created_at=created_at-? WHERE task_id=(SELECT id FROM tasks WHERE 't'||seq=?)`,
		} {
			if _, err := db.Exec(statement, by.Milliseconds(), task.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	passes := func(n int) {
		t.Helper()
		for range n {
			runWatchPass(t, f.binary, f.repo, f.leadEnv)
		}
	}

	stalled := f.start(t, "t1", "change", "")
	idle := f.start(t, "t2", "change", "")
	approval := f.start(t, "t3", "change", "")
	claudeLimit := f.start(t, "t4", "change", "")
	piLimit := f.start(t, "t5", "change", "")
	exited := f.start(t, "t6", "change", "")
	background := f.start(t, "t7", "change", "")
	resumed := f.start(t, "t8", "change", "")

	hook(stalled, "claude", "UserPromptSubmit", `{}`)
	hook(idle, "claude", "UserPromptSubmit", `{}`)
	hook(idle, "claude", "Stop", `{}`)
	hook(approval, "claude", "UserPromptSubmit", `{}`)
	hook(approval, "claude", "PermissionRequest", `{}`)
	hook(approval, "claude", "Notification", `{"notification_type":"permission_prompt"}`)
	hook(claudeLimit, "claude", "UserPromptSubmit", `{}`)
	hook(claudeLimit, "claude", "StopFailure", `{"error":"rate_limit","last_assistant_message":"You've hit your 5-hour limit · resets 1:30pm (Asia/Bangkok)"}`)
	hook(piLimit, "pi", "agent_start", `{}`)
	hook(piLimit, "pi", "tool_call", `{}`)
	hook(piLimit, "pi", "agent_end", `{"messages":[{"role":"assistant","stopReason":"error","errorMessage":"OpenAI API error (503): {\"message\":\"[codex/gpt-6-astra] [400]: {\\\"error\\\":{\\\"code\\\":\\\"model_not_found\\\",\\\"message\\\":\\\"The 'gpt-6-astra' model (reset after 8m 25s)\"}"}]}`)
	hook(piLimit, "pi", "agent_settled", `{}`)
	hook(exited, "claude", "UserPromptSubmit", `{}`)
	hook(exited, "claude", "SessionEnd", `{"reason":"other"}`)
	hook(background, "claude", "UserPromptSubmit", `{}`)
	hook(background, "claude", "Stop", `{"background_tasks":[{"id":"b1","type":"shell","status":"running","command":"go test ./..."}]}`)
	hook(resumed, "pi", "agent_settled", `{}`) // answered with the nudge
	hook(resumed, "pi", "agent_settled", `{}`)
	// Let Watch record the initial worktree fingerprints before aging progress.
	passes(1)
	for _, task := range []contractTask{stalled, idle, approval, background, resumed} {
		backdate(task, time.Minute)
	}
	hook(resumed, "pi", "tool_call", `{"toolName":"bash","input":{"command":"greenhouse axi pipeline"}}`)
	var status string
	if err := db.QueryRow(`SELECT agent_status FROM tasks WHERE 't'||seq=?`, resumed.ID).Scan(&status); err != nil || status != "working" {
		t.Fatalf("%s: agent status %q (%v) after a tool_call, want working", resumed.ID, status, err)
	}
	idleNotices := func() (n int) {
		t.Helper()
		if err := db.QueryRow(`SELECT COUNT(*) FROM inbox n JOIN tasks t ON t.id=n.task_id WHERE 't'||t.seq=? AND json_extract(n.data_json,'$.posture')='idle_without_report'`, resumed.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if waitForWatchPasses(t, f.binary, f.repo, f.leadEnv, 20, func() bool { return idleNotices() > 0 }) {
		t.Fatalf("%s: idle Notice while a tool_call followed turn_end", resumed.ID)
	}
	hook(resumed, "pi", "agent_settled", `{}`)
	if !waitForWatchPasses(t, f.binary, f.repo, f.leadEnv, 20, func() bool { return idleNotices() == 1 }) {
		t.Fatalf("%s: no idle Notice after a real stop", resumed.ID)
	}
	notices := []struct {
		task contractTask
		kind string
	}{{stalled, "task_stuck"}, {idle, "task_stuck"}, {approval, "task_approval_wait"}, {claudeLimit, "task_quota"}, {piLimit, "task_quota"}, {exited, "task_exited"}, {background, "task_stuck"}}
	for _, want := range notices {
		if !waitForWatchPasses(t, f.binary, f.repo, f.leadEnv, 20, func() bool { return count(want.task, want.kind) >= 1 }) {
			t.Fatalf("%s: no %s Notice", want.task.ID, want.kind)
		}
	}
	// Later passes add nothing: one Notice per fact, and a usage limit or an
	// exit is not also reported as stuck.
	passes(4)
	for _, want := range notices {
		if got := count(want.task, want.kind); got != 1 {
			t.Errorf("%s: %d %s Notices, want 1", want.task.ID, got, want.kind)
		}
	}
	for _, task := range []contractTask{claudeLimit, piLimit, exited, approval} {
		if got := count(task, "task_stuck"); got != 0 {
			t.Errorf("%s: %d task_stuck Notices, want 0", task.ID, got)
		}
	}
	var posture string
	if err := db.QueryRow(`SELECT json_extract(n.data_json,'$.posture') FROM inbox n JOIN tasks t ON t.id=n.task_id WHERE t.seq=7 AND n.kind='task_stuck'`).Scan(&posture); err != nil || posture != "stalled" {
		t.Errorf("t7: task_stuck posture %q (%v), want stalled", posture, err)
	}
	var line string
	if err := db.QueryRow(`SELECT n.summary FROM inbox n JOIN tasks t ON t.id=n.task_id WHERE t.seq=5 AND n.kind='task_quota'`).Scan(&line); err != nil {
		t.Fatal(err)
	}
	t.Logf("t5 task_quota: %s", line)

	// Two hours on: every Task whose fact was already raised stays quiet.
	var before int64
	if err := db.QueryRow(`SELECT COALESCE(MAX(id),0) FROM inbox`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	for _, task := range []contractTask{stalled, idle, approval, claudeLimit, piLimit, exited, background, resumed} {
		backdate(task, 2*time.Hour)
	}
	passes(5)
	rows, err := db.Query(`SELECT kind, COALESCE(task_id,0), summary FROM inbox WHERE id>?`, before)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var kind, summary string
		var taskID int64
		if err := rows.Scan(&kind, &taskID, &summary); err != nil {
			t.Fatal(err)
		}
		t.Errorf("2-hour idle run raised %s for Task %d: %s", kind, taskID, summary)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}
