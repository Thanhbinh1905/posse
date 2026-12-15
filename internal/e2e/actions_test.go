//go:build e2e

package e2e

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/daemon"
	"github.com/thanhbinh1905/posse/internal/store"
)

func TestActionUnexpectedExit(t *testing.T) {
	f := newContractFixture(t, "local")
	contractWrite(t, filepath.Join(f.root, "bin", "claude"), `#!/bin/sh
set -eu
printf '%s' "$$" > "$POSSE_TEST_ROOT/worker-pid"
herdr pane report-agent "$HERDR_PANE_ID" --source posse.fake --agent claude --state idle >/dev/null
while IFS= read -r line; do
 herdr pane report-agent "$HERDR_PANE_ID" --source posse.fake --agent claude --state working >/dev/null
 env > "$POSSE_TEST_ROOT/env-$HERDR_PANE_ID.pending"
 mv "$POSSE_TEST_ROOT/env-$HERDR_PANE_ID.pending" "$POSSE_TEST_ROOT/env-$HERDR_PANE_ID"
done
`, 0700)
	task := f.start(t, "t1", "change", "")
	f.workerEnv(t, task)
	raw, err := os.ReadFile(filepath.Join(f.root, "worker-pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 1 {
		t.Fatalf("invalid worker PID: %s", raw)
	}
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	db, err := store.OpenReadOnly(f.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		var count int
		if err := db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM notices WHERE kind='task_exited'`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("unexpected exit raised %d task_exited notices, want 1", count)
		}
	}
	if !waitForCondition(15*time.Second, func() bool {
		var pending int
		err := db.QueryRow(`SELECT COUNT(*) FROM events WHERE applied_at=0 AND task_id IS NOT NULL`).Scan(&pending)
		return err == nil && pending == 0
	}) {
		t.Fatal("daemon did not apply exit events")
	}
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM notices WHERE kind='task_exited'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("unexpected exit raised %d task_exited notices after all events applied: %v", count, err)
	}
}

func TestActionDeliberateStops(t *testing.T) {
	f := newContractFixture(t, "local")
	script := strings.Replace(fakeBusyHarness, `append(input_log, kind + ":" + text)`, `append(input_log, kind + ":" + text)
                with open(os.path.join(root, "env-" + pane), "w") as output:
                    output.write("\n".join(k + "=" + v for k,v in os.environ.items()))`, 1)
	script = strings.Replace(script, "import termios", "import signal\nimport termios", 1)
	script = strings.Replace(script, "try:\n    while True:", "signal.signal(signal.SIGTERM, lambda *_: sys.exit(0))\ntry:\n    while True:", 1)
	contractWrite(t, filepath.Join(f.root, "bin", "claude"), script, 0700)
	task := f.start(t, "t1", "change", "")
	f.ok(t, f.repo, f.leadEnv, "send", "t1", "--interrupt", "Continue with the redirected instruction")
	f.ok(t, f.repo, f.leadEnv, "relaunch", "t1")
	f.ok(t, f.repo, f.leadEnv, "close", "t1", "--discard", "--user-approved", "Discard this isolated test task")
	db, err := store.OpenReadOnly(f.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if !waitForCondition(15*time.Second, func() bool {
		var pending int
		err := db.QueryRow(`SELECT COUNT(*) FROM events WHERE applied_at=0 AND task_id IS NOT NULL`).Scan(&pending)
		return err == nil && pending == 0
	}) {
		t.Fatal("daemon did not apply exit events")
	}
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM notices WHERE kind='task_exited'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("deliberate stops raised %d exits: %v", count, err)
	}
	for _, kind := range []string{"interrupt", "relaunch", "close"} {
		if err := db.QueryRow(`SELECT COUNT(*) FROM actions WHERE kind=? AND state='done'`, kind).Scan(&count); err != nil || count != 1 {
			t.Fatalf("%s completed actions = %d: %v", kind, count, err)
		}
	}
	if _, err := os.Stat(task.Worktree); !os.IsNotExist(err) {
		t.Fatalf("close kept worktree: %v", err)
	}
}

func TestActionDaemonResumesClose(t *testing.T) {
	f := newContractFixture(t, "local")
	task := f.start(t, "t1", "change", "")
	if err := daemon.Stop(context.Background(), f.home); err != nil {
		t.Fatal(err)
	}
	crashEnv := setEnv(f.leadEnv, "POSSE_INTENT_CRASH_AT", "teardown:before:worker.stop")
	out, err := f.command(t, f.repo, crashEnv, "close", "t1", "--discard", "--user-approved", "Discard this isolated test task")
	if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 86 {
		t.Fatalf("close did not stop after recording its action: %v %s", err, out)
	}
	marker := filepath.Join(f.root, "close-paused")
	env := setEnv(f.env, "POSSE_INTENT_PAUSE_AT", "teardown:after:panes.close")
	env = setEnv(env, "POSSE_INTENT_PAUSE_FILE", marker)
	start := func(env []string) *exec.Cmd {
		cmd := exec.Command(f.binary, "_daemon")
		cmd.Dir, cmd.Env = f.repo, env
		log, err := os.Create(filepath.Join(f.root, "daemon-proof.log"))
		if err != nil {
			t.Fatal(err)
		}
		cmd.Stdout, cmd.Stderr = log, log
		if err := cmd.Start(); err != nil {
			log.Close()
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if cmd.ProcessState == nil {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}
			log.Close()
		})
		return cmd
	}
	first := start(env)
	if !waitForCondition(20*time.Second, func() bool { _, err := os.Stat(marker); return err == nil }) {
		t.Fatalf("daemon did not reach close checkpoint: %s", readTestFile(t, filepath.Join(f.root, "daemon-proof.log")))
	}
	if err := first.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = first.Wait()
	second := start(f.env)
	db, err := store.OpenReadOnly(f.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if !waitForCondition(20*time.Second, func() bool {
		var complete bool
		err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM tasks t JOIN actions a ON a.task_id=t.id WHERE t.seq=1 AND t.state='torn-down' AND a.kind='close' AND a.state='done')`).Scan(&complete)
		return err == nil && complete
	}) {
		t.Fatalf("restarted daemon did not finish close: %s", readTestFile(t, filepath.Join(f.root, "daemon-proof.log")))
	}
	if _, err := os.Stat(task.Worktree); !os.IsNotExist(err) {
		t.Fatalf("worktree retained: %v", err)
	}
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM actions WHERE kind='close' AND state='done'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("completed close actions %d: %v", count, err)
	}
	_ = second.Process.Kill()
	_ = second.Wait()
}
