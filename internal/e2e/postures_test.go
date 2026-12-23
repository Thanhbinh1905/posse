//go:build e2e

package e2e

import (
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/store"
)

func TestApprovalWaitNoticeRequiresOpenPrompt(t *testing.T) {
	f := newContractFixture(t, "local")
	task := f.start(t, "t1", "change", "")
	workerEnv := f.workerEnv(t, task)
	db, err := store.Open(f.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	reportAgent := func(state string) {
		t.Helper()
		cmd := exec.Command("herdr", "pane", "report-agent", task.Pane, "--source", "posse.fake", "--agent", "claude", "--state", state)
		cmd.Env = f.env
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("report pane state %s: %v\n%s", state, err, output)
		}
	}
	backdateApproval := func() {
		t.Helper()
		for _, statement := range []string{
			`UPDATE events SET received_at=received_at-60000 WHERE id=(SELECT MAX(id) FROM events WHERE task_id=(SELECT id FROM tasks WHERE seq=1) AND kind='approval_wait')`,
			`UPDATE actions SET created_at=created_at-60000 WHERE task_id=(SELECT id FROM tasks WHERE seq=1) AND kind IN ('launch','relaunch')`,
		} {
			if _, err := db.Exec(statement); err != nil {
				t.Fatal(err)
			}
		}
	}
	count := func() int {
		t.Helper()
		var n int
		if err := db.QueryRow(`SELECT count(*) FROM inbox WHERE task_id=(SELECT id FROM tasks WHERE seq=1) AND kind='task_approval_wait'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	f.ok(t, task.Worktree, workerEnv, "_event", "claude", "PermissionRequest", `{}`)
	backdateApproval()
	reportAgent("working")
	runWatchPass(t, f.binary, f.repo, f.leadEnv)
	if got := count(); got != 0 {
		t.Fatalf("pane resumed work but Watch raised %d approval Notices", got)
	}

	reportAgent("blocked")
	runWatchPass(t, f.binary, f.repo, f.leadEnv)
	if got := count(); got != 1 {
		t.Fatalf("open prompt raised %d approval Notices, want 1", got)
	}

	for i, prompt := range []struct{ source, event string }{
		{"claude", "PermissionRequest"},
		{"codex", "PermissionRequest"},
		{"pi", "ui_prompt_start"},
	} {
		reportAgent("working")
		f.ok(t, task.Worktree, workerEnv, "_event", "claude", "UserPromptSubmit", `{}`)
		f.ok(t, task.Worktree, workerEnv, "_event", prompt.source, prompt.event, `{}`)
		backdateApproval()
		reportAgent("blocked")
		runWatchPass(t, f.binary, f.repo, f.leadEnv)
		if got, want := count(), i+2; got != want {
			t.Fatalf("%s open prompt raised %d approval Notices, want %d", prompt.source, got, want)
		}
	}
	runWatchPass(t, f.binary, f.repo, f.leadEnv)
	if got := count(); got != 4 {
		t.Fatalf("repeated pass raised %d approval Notices, want 4", got)
	}
}

// Each posture raises one Notice through the daemon, from native harness
// events sent with `posse _event`, and a long idle run raises none.
func TestPostureNotices(t *testing.T) {
	f := newContractFixture(t, "local")
	for _, setting := range [][2]string{{"stall_after", "4s"}, {"idle_after", "2s"}, {"max_workers", "9"}} {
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
	piError := f.start(t, "t5", "change", "")
	exited := f.start(t, "t6", "change", "")
	background := f.start(t, "t7", "change", "")
	piRecovered := f.start(t, "t8", "change", "")
	hung := f.start(t, "t9", "change", "")

	hook(stalled, "pi", "agent_settled", `{}`) // answered with the nudge
	hook(stalled, "pi", "agent_settled", `{}`)
	hook(stalled, "pi", "tool_call", `{}`) // a resumed turn with no turn_start
	hook(idle, "claude", "UserPromptSubmit", `{}`)
	hook(idle, "claude", "Stop", `{}`)
	hook(approval, "claude", "UserPromptSubmit", `{}`)
	hook(approval, "claude", "PermissionRequest", `{}`)
	hook(approval, "claude", "Notification", `{"notification_type":"permission_prompt"}`)
	approvalPane := exec.Command("herdr", "pane", "report-agent", approval.Pane, "--source", "posse.fake", "--agent", "claude", "--state", "blocked")
	approvalPane.Env = f.env
	if output, err := approvalPane.CombinedOutput(); err != nil {
		t.Fatalf("mark approval pane blocked: %v\n%s", err, output)
	}
	hook(claudeLimit, "claude", "UserPromptSubmit", `{}`)
	hook(claudeLimit, "claude", "StopFailure", `{"error":"rate_limit","last_assistant_message":"You've hit your 5-hour limit · resets 1:30pm (Asia/Bangkok)"}`)
	hook(piError, "pi", "agent_start", `{}`)
	hook(piError, "pi", "agent_end", `{"messages":[{"role":"assistant","stopReason":"error","errorMessage":"stream error: stream disconnected before completion: stream closed before response.completed"}]}`)
	hook(piError, "pi", "agent_settled", `{}`)
	hook(piError, "pi", "agent_start", `{}`)
	hook(piError, "pi", "agent_end", `{"messages":[{"role":"assistant","stopReason":"error","errorMessage":"stream error: stream disconnected before completion: stream closed before response.completed"}]}`)
	postures, err := db.PostureRows(t.Context(), f.project.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range postures {
		if row.Seq == 5 && (row.Last != "turn_start" || row.Turn != "turn_start" || row.ProviderError != "") {
			t.Errorf("provider error changed activity: Last=%q Turn=%q error=%q", row.Last, row.Turn, row.ProviderError)
		}
	}
	var status string
	if err := db.QueryRow(`SELECT agent_status FROM tasks WHERE seq=5`).Scan(&status); err != nil || status != "working" {
		t.Errorf("provider error set agent_status to %q (%v), want working", status, err)
	}
	hook(piError, "pi", "agent_settled", `{}`)
	hook(piRecovered, "pi", "agent_start", `{}`)
	hook(piRecovered, "pi", "agent_end", `{"messages":[{"role":"assistant","stopReason":"error","errorMessage":"stream error: stream disconnected before completion: stream closed before response.completed"}]}`)
	hook(piRecovered, "pi", "agent_settled", `{}`)
	hook(piRecovered, "pi", "agent_start", `{}`)
	hook(piRecovered, "pi", "agent_end", `{"messages":[{"role":"assistant","stopReason":"stop"}]}`)
	hook(piRecovered, "pi", "agent_settled", `{}`)
	hook(exited, "claude", "UserPromptSubmit", `{}`)
	hook(exited, "claude", "SessionEnd", `{"reason":"other"}`)
	hook(background, "claude", "UserPromptSubmit", `{}`)
	hook(background, "claude", "Stop", `{"background_tasks":[{"id":"b1","type":"shell","status":"running","command":"go test ./..."}]}`)
	var unread int
	if err := db.QueryRow(`SELECT COUNT(*) FROM events WHERE kind IN ('exit','approval_wait','nudge','tool_call') AND data_json<>'{}'`).Scan(&unread); err != nil || unread != 0 {
		t.Errorf("%d events keep a hook payload that Posse never reads (%v)", unread, err)
	}
	// This test process stands for a live `posse publish` that makes no progress.
	if _, err := db.Exec(`INSERT INTO actions(project_id,task_id,command,step,owner_pid,updated_at) SELECT project_id,id,'publish','started',?,? FROM tasks WHERE seq=9`, os.Getpid(), time.Now().Add(-time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	// Let Watch record the initial worktree fingerprints before aging progress.
	passes(1)
	for _, task := range []contractTask{stalled, idle, approval, background} {
		backdate(task, time.Minute)
	}

	notices := []struct {
		task contractTask
		kind string
	}{{stalled, "task_stuck"}, {idle, "task_stuck"}, {piError, "task_stuck"}, {piRecovered, "task_stuck"}, {approval, "task_approval_wait"}, {claudeLimit, "task_quota"}, {exited, "task_exited"}, {background, "task_stuck"}, {hung, "task_stuck"}}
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
	for _, task := range []contractTask{claudeLimit, exited, approval} {
		if got := count(task, "task_stuck"); got != 0 {
			t.Errorf("%s: %d task_stuck Notices, want 0", task.ID, got)
		}
	}
	var posture string
	if err := db.QueryRow(`SELECT group_concat(json_extract(n.data_json,'$.posture')||' '||t.agent_status ORDER BY t.seq) FROM inbox n JOIN tasks t ON t.id=n.task_id WHERE t.seq IN (1,7) AND n.kind='task_stuck'`).Scan(&posture); err != nil || posture != "stalled working,stalled idle" {
		t.Errorf("t1,t7: task_stuck posture and status %q (%v)", posture, err)
	}
	var hangs string
	if err := db.QueryRow(`SELECT summary FROM inbox WHERE task_id=(SELECT id FROM tasks WHERE seq=9) AND kind='task_stuck'`).Scan(&hangs); err != nil || !strings.HasPrefix(hangs, "t9: `posse publish` has been running for 1m") {
		t.Errorf("hung command summary = %q (%v)", hangs, err)
	}
	if got := count(piError, "task_quota"); got != 0 {
		t.Errorf("%s: %d task_quota Notices, want 0", piError.ID, got)
	}
	var summary string
	if err := db.QueryRow(`SELECT summary FROM inbox WHERE task_id=(SELECT id FROM tasks WHERE seq=5) AND kind='task_stuck'`).Scan(&summary); err != nil || !strings.Contains(summary, "last provider error: stream error: stream disconnected before completion") {
		t.Errorf("provider error summary = %q (%v)", summary, err)
	}
	if err := db.QueryRow(`SELECT summary FROM inbox WHERE task_id=(SELECT id FROM tasks WHERE seq=8) AND kind='task_stuck'`).Scan(&summary); err != nil || strings.Contains(summary, "last provider error:") {
		t.Errorf("recovered turn summary = %q (%v), want no old provider error", summary, err)
	}
	var errors, nudges int
	if err := db.QueryRow(`SELECT COUNT(*) FROM events WHERE task_id=(SELECT id FROM tasks WHERE seq=5) AND kind='provider_error' AND data_json='{"error":"stream error: stream disconnected before completion: stream closed before response.completed"}'`).Scan(&errors); err != nil || errors != 2 {
		t.Errorf("stored provider errors = %d (%v), want 2 sanitized errors", errors, err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM events WHERE task_id=(SELECT id FROM tasks WHERE seq=5) AND kind='nudge'`).Scan(&nudges); err != nil || nudges != 1 {
		t.Errorf("nudge count = %d (%v), want 1", nudges, err)
	}
	var line string
	if err := db.QueryRow(`SELECT n.summary FROM inbox n JOIN tasks t ON t.id=n.task_id WHERE t.seq=4 AND n.kind='task_quota'`).Scan(&line); err != nil {
		t.Fatal(err)
	}
	t.Logf("t5 task_quota: %s", line)

	// Two hours on: every Task whose fact was already raised stays quiet.
	var before int64
	if err := db.QueryRow(`SELECT COALESCE(MAX(id),0) FROM inbox`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	for _, task := range []contractTask{stalled, idle, approval, claudeLimit, exited, background} {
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
