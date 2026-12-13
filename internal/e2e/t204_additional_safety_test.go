//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

// A successful read may defer maintenance. Wait for the recorded Teardown
// outcome, not just the foreground CLI's exit status.
func showAfterActiveTeardown(t *testing.T, f *prLifecycleFixture, taskID string) string {
	t.Helper()
	command := exec.Command(f.binary, "show", taskID)
	command.Dir, command.Env = f.repo, f.leadEnv
	output, err := command.CombinedOutput()
	result, err := finishShowAfterTeardown(t, f, taskID, output, err)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func finishShowAfterTeardown(t *testing.T, f *prLifecycleFixture, taskID string, output []byte, err error) (string, error) {
	t.Helper()
	if err != nil && !strings.Contains(string(output), `"teardown_in_progress"`) {
		task, taskErr := f.db.Task(context.Background(), f.project.ID, taskID)
		stateRaceDuringTeardown := strings.Contains(string(output), "Task state changed concurrently") && taskErr == nil && (task.State == store.StateMerged || task.State == store.StateTornDown)
		if !stateRaceDuringTeardown {
			var transitions []store.TransitionRecord
			var transitionsErr error
			if taskErr == nil {
				transitions, transitionsErr = f.db.TaskTransitions(context.Background(), task.ID, 20)
			}
			return "", fmt.Errorf("posse show %s: %w\n%s\nTask=%#v (%v)\nTransitions=%#v (%v)", taskID, err, output, task, taskErr, transitions, transitionsErr)
		}
	}
	if !waitForCondition(30*time.Second, func() bool {
		task, taskErr := f.db.Task(context.Background(), f.project.ID, taskID)
		return taskErr == nil && task.State == store.StateTornDown
	}) {
		task, taskErr := f.db.Task(context.Background(), f.project.ID, taskID)
		notices, noticeErr := f.db.Notices(context.Background(), f.project.ID, false)
		return "", fmt.Errorf("Task %s Teardown did not finish: task=%#v taskErr=%v Notices=%#v noticeErr=%v show=%s", taskID, task, taskErr, notices, noticeErr, output)
	}
	command := exec.Command(f.binary, "show", taskID)
	command.Dir, command.Env = f.repo, f.leadEnv
	result, err := command.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("posse show %s after Teardown: %w\n%s", taskID, err, result)
	}
	return string(result), nil
}

func TestShowWaitsForDeferredTeardown(t *testing.T) {
	t.Parallel()
	f := newPRLifecycleFixture(t)
	defer f.db.Close()
	ctx := context.Background()
	brief := filepath.Join(f.root, "change.md")
	if err := os.WriteFile(brief, []byte("---\ntype: change\ntitle: PR lifecycle change\ndone_when: committed work\n---\nMake a PR change.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.startAndComplete(t, brief, "t1")
	runPosse(t, f.binary, f.repo, f.leadEnv, "merge", "t1")
	task := f.mustTask(t, "t1")
	merged := f.mergeOnLocalOrigin(t, task, "t1")
	// Hold the poll until the foreground read has returned, so the Watch
	// cannot complete Teardown before this test exercises its wait condition.
	var token string
	if !waitForCondition(5*time.Second, func() bool {
		var err error
		token, err = f.db.ClaimPRPoll(ctx, f.project.ID, time.Now(), 0, true)
		if err != nil {
			t.Fatal(err)
		}
		return token != ""
	}) {
		t.Fatal("could not reserve the fixture PR poll")
	}
	defer f.db.ReleasePRPoll(ctx, f.project.ID, token)
	f.writeGraphQL(t, "pr1", "MERGED", "SUCCESS", "APPROVED", "MERGEABLE", merged, task.GatedSHA)
	writer, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()
	// Change Herdr evidence while SQLite is locked. The read-only show must
	// defer its observation write and successfully display recorded state.
	client := herdr.NewWithEnv("herdr", f.env)
	if _, err := client.Run(ctx, "pane", "report-agent", task.PaneID, "--source", "posse.fake", "--agent", "claude", "--state", "idle", "--agent-session-id", "7f78f9b4-a44b-4c86-844b-6cb5c0dc9d4a"); err != nil {
		t.Fatal(err)
	}
	command := exec.Command(f.binary, "show", "t1")
	command.Dir, command.Env = f.repo, f.leadEnv
	output, showErr := command.CombinedOutput()
	if showErr != nil || !strings.Contains(string(output), "observations were deferred") {
		t.Fatalf("show did not reproduce a successful deferred read: err=%v output=%s", showErr, output)
	}
	if err := writer.Rollback(); err != nil {
		t.Fatal(err)
	}
	finished := make(chan error, 1)
	go func() {
		_, err := finishShowAfterTeardown(t, f, "t1", output, showErr)
		finished <- err
	}()
	select {
	case err := <-finished:
		t.Fatalf("successful deferred show was mistaken for completed Teardown: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	if err := f.db.ReleasePRPoll(ctx, f.project.ID, token); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-finished:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(35 * time.Second):
		t.Fatal("Teardown waiter did not finish after releasing the fixture poll")
	}
	if task := f.mustTask(t, "t1"); task.State != store.StateTornDown {
		t.Fatalf("deferred Teardown did not complete: %#v", task)
	}
}

const t204MapCachePython = `import ctypes, os, pathlib, sys, time
cache = pathlib.Path(sys.argv[1])
if not cache.exists():
    cache.write_bytes(bytes(65536))
libc = ctypes.CDLL(None, use_errno=True)
libc.mmap.restype = ctypes.c_void_p
libc.mmap.argtypes = [ctypes.c_void_p, ctypes.c_size_t, ctypes.c_int, ctypes.c_int, ctypes.c_int, ctypes.c_long]
fd = os.open(cache, os.O_RDONLY)
p = libc.mmap(None, 65536, 1, 2, fd, 0)
if p == ctypes.c_void_p(-1).value:
    raise OSError(ctypes.get_errno(), 'mmap failed')
os.close(fd)
os.chdir(sys.argv[2])
pathlib.Path(sys.argv[3]).write_text('ready')
while True:
    time.sleep(0.1)
`

func TestWorkerMappingIsStoppedBeforeRelease(t *testing.T) {
	t.Parallel()
	f := newPRLifecycleFixture(t)
	defer f.db.Close()
	if err := os.WriteFile(filepath.Join(f.root, "map-cache.py"), []byte(t204MapCachePython), 0o600); err != nil {
		t.Fatal(err)
	}
	agentPath := filepath.Join(f.root, "bin", "claude")
	agent, err := os.ReadFile(agentPath)
	if err != nil {
		t.Fatal(err)
	}
	// Keep the mapped helper a direct Worker child; setsid may fork and sever
	// the process ancestry Teardown retains to authorize cleanup.
	injection := "python3 \"$POSSE_TEST_ROOT/map-cache.py\" \"$TMPDIR/mapped-cache\" \"$POSSE_TEST_ROOT\" \"$POSSE_TEST_ROOT/mapped-ready\" </dev/null >/dev/null 2>&1 &\n    echo $! > \"$POSSE_TEST_ROOT/mapped-pid\"\n    printf 'worker change %s\\n'"
	updated := strings.Replace(string(agent), "printf 'worker change %s\\n'", injection, 1)
	if updated == string(agent) {
		t.Fatal("Worker mapping injection did not match fixture agent")
	}
	if err := os.WriteFile(agentPath, []byte(updated), 0o700); err != nil {
		t.Fatal(err)
	}
	brief := filepath.Join(f.root, "change.md")
	if err := os.WriteFile(brief, []byte("---\ntype: change\ntitle: PR lifecycle change\ndone_when: committed work\n---\nMake a PR change.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.startAndComplete(t, brief, "t1")
	if !waitForCondition(3*time.Second, func() bool { _, err := os.Stat(filepath.Join(f.root, "mapped-ready")); return err == nil }) {
		t.Fatal("actual Worker did not start its cache mapping")
	}
	pidBytes, err := os.ReadFile(filepath.Join(f.root, "mapped-pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if err != nil || pid < 2 {
		t.Fatalf("invalid Worker child PID: %q %v", pidBytes, err)
	}
	boot, start, err := store.ProcessIdentityForPID(pid)
	if err != nil {
		t.Fatal(err)
	}
	process := teardownFixtureProcess{PID: pid, BootID: boot, StartTime: start}
	t.Cleanup(func() {
		if teardownFixtureProcessRunning(process) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	scratch := filepath.Join(f.home, "scratch", "shop", "t1")
	cache := filepath.Join(scratch, "mapped-cache")
	maps, err := os.ReadFile(fmt.Sprintf("/proc/%d/maps", pid))
	if err != nil || !strings.Contains(string(maps), cache) {
		t.Fatalf("actual Worker cache mapping missing: %s %v", maps, err)
	}
	runPosse(t, f.binary, f.repo, f.leadEnv, "merge", "t1")
	task := f.mustTask(t, "t1")
	merged := f.mergeOnLocalOrigin(t, task, "t1")
	f.writeGraphQL(t, "pr1", "MERGED", "SUCCESS", "APPROVED", "MERGEABLE", merged, task.GatedSHA)
	showAfterActiveTeardown(t, f, "t1")
	task = f.mustTask(t, "t1")
	if task.State != store.StateTornDown {
		t.Fatalf("actual Worker did not finish Teardown: %#v", task)
	}
	if _, err := os.Stat(scratch); !os.IsNotExist(err) {
		t.Fatalf("scratch path remains: %v", err)
	}
	if teardownFixtureProcessRunning(process) {
		t.Errorf("actual Worker-owned process survived Teardown despite its scratch cache mapping")
	}
}
