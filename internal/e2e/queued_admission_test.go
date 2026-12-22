//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/store"
)

// queuedAdmissionFixture holds t1 in the only Worker slot and queues t2 behind
// it. No hidden Project watch runs, so only the test's commands admit t2.
type queuedAdmissionFixture struct {
	*workerTabsFixture
}

func newQueuedAdmissionFixture(t *testing.T) queuedAdmissionFixture {
	t.Helper()
	return queueBehindSlot(t, newWorkerTabsFixtureWithManualWatchOwner(t))
}

// queueBehindSlot fills the only Worker slot of f with t1 and queues t2.
func queueBehindSlot(t *testing.T, f *workerTabsFixture) queuedAdmissionFixture {
	t.Helper()
	config := "delivery = \"local\"\nmax_workers = 1\n[lead]\nharness = \"claude\"\n\n[defaults]\nauto_teardown = \"never\"\n\n[profiles.deep]\nharness = \"claude\"\n\n[dispatch]\ndefault = \"deep\"\n"
	if err := os.WriteFile(filepath.Join(f.home, "config.toml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	f.start(t, "t1", "Holds the slot", "holds-slot")
	brief := filepath.Join(f.root, "queued.md")
	if err := os.WriteFile(brief, []byte("---\ntype: change\ntitle: Queued worker\ndone_when: the test tears it down\n---\nWait.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if output := runPosse(t, f.binary, f.repo, f.leadEnv, "start", "--brief", brief, "--name", "queued-worker", "--queue"); !strings.Contains(output, "queued") {
		t.Fatalf("start --queue did not queue: %s", output)
	}
	f.waitState(t, "t2", store.StateQueued)
	return queuedAdmissionFixture{f}
}

// freeSlot tears t1 down, which makes room for the queued t2.
func (f queuedAdmissionFixture) freeSlot(t *testing.T) {
	t.Helper()
	f.fail(t, "t1")
	f.exitWorker(t, "t1")
	output := runPosse(t, f.binary, f.repo, f.leadEnv, "close", "t1", "--discard", "--quote", "User approved the queued admission test")
	if !strings.Contains(output, "torn-down") {
		t.Fatalf("teardown did not free the slot: %s", output)
	}
	if task := f.task(t, "t2"); task.State != store.StateQueued {
		t.Fatalf("t2 left the queue before any command reconciled: %#v", task.State)
	}
}

// TestQueuedTaskAdmittedAtFreedSlotStarts queues a Task at capacity, frees the
// slot by Teardown and expects the next command to admit and start it.
func TestQueuedTaskAdmittedAtFreedSlotStarts(t *testing.T) {
	t.Parallel()
	f := newQueuedAdmissionFixture(t)
	f.freeSlot(t)
	runPosse(t, f.binary, f.repo, f.leadEnv, "status")
	f.waitState(t, "t2", stateWorking)
	if task := f.task(t, "t2"); task.Launches != 1 || task.PaneID == "" {
		t.Fatalf("admitted Task did not launch its Worker: %#v", task)
	}
}

// TestQueuedTaskAdmittedByOneWatchPoll frees the slot and runs no reconciling
// command; a single Project watch poll must admit and start the queued Task.
func TestQueuedTaskAdmittedByOneWatchPoll(t *testing.T) {
	t.Parallel()
	f := newQueuedAdmissionFixture(t)
	f.freeSlot(t)
	runWatchPass(t, f.binary, f.repo, setEnv(f.leadEnv, "POSSE_WATCH_TOKEN", ""))
	if task := f.task(t, "t2"); task.State == store.StateQueued {
		t.Fatalf("one watch poll left t2 queued with a free Worker slot: %#v", task.State)
	}
	f.waitState(t, "t2", stateWorking)
}

// TestQueuedTaskWaitsOutBusySandboxLock holds the machine-wide Sandbox lock, as
// a slow command would. t2 stays queued instead of failing, a foreground start
// gets a retryable error, and t2 starts by itself once the lock is free.
func TestQueuedTaskWaitsOutBusySandboxLock(t *testing.T) {
	t.Parallel()
	f := newQueuedAdmissionFixture(t)
	f.freeSlot(t)
	lock, err := os.OpenFile(filepath.Join(f.home, "posse.db.mount-lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	runPosse(t, f.binary, f.repo, f.leadEnv, "status")
	if task := f.task(t, "t2"); task.State != store.StateQueued || task.Declared != "" || task.Branch != "" {
		t.Fatalf("t2 did not return to the queue: %#v", task)
	}
	if show := runPosse(t, f.binary, f.repo, f.leadEnv, "status", "t2"); !strings.Contains(show, "waiting to retry") {
		t.Fatalf("status t2 does not explain the retry: %s", show)
	}
	start := exec.Command(f.binary, "start", "--brief", filepath.Join(f.root, "queued.md"), "--name", "foreground")
	start.Dir, start.Env = f.repo, f.leadEnv
	if output, err := start.CombinedOutput(); err == nil || !strings.Contains(string(output), "store_busy") || !strings.Contains(string(output), `",true,[`) {
		t.Fatalf("foreground start under a held lock: err=%v output=%s", err, output)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if !waitForCondition(60*time.Second, func() bool {
		runPosse(t, f.binary, f.repo, f.leadEnv, "status")
		return f.task(t, "t2").Launches == 1
	}) {
		t.Fatalf("t2 did not start after the lock was released: %#v", f.task(t, "t2"))
	}
	f.waitState(t, "t2", stateWorking)
}

// TestQueuedTaskStartSurvivesKilledCaller kills the foreground command that
// admitted t2 while the start is under way. The start runs detached, so t2
// still reaches working.
func TestQueuedTaskStartSurvivesKilledCaller(t *testing.T) {
	t.Parallel()
	f := newQueuedAdmissionFixture(t)
	f.freeSlot(t)
	marker := filepath.Join(f.root, "queued-start-paused")
	caller := exec.Command(f.binary, "status")
	caller.Dir = f.repo
	caller.Env = setEnv(setEnv(f.leadEnv, "POSSE_INTENT_PAUSE_AT", "start:after:pane.record"), "POSSE_INTENT_PAUSE_FILE", marker)
	caller.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var output bytes.Buffer
	caller.Stdout, caller.Stderr = &output, &output
	if err := caller.Start(); err != nil {
		t.Fatal(err)
	}
	if !waitForCondition(30*time.Second, func() bool { _, err := os.Stat(marker); return err == nil }) {
		t.Fatalf("queued start never reached its pause: %s", output.String())
	}
	if task := f.task(t, "t2"); task.State != store.StateActive || task.Declared != "" || task.PaneID == "" {
		t.Fatalf("t2 was not mid-start: %#v", task)
	}
	// The User interrupting the Lead kills the foreground command's group.
	if err := syscall.Kill(-caller.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_ = caller.Wait()
	if err := os.WriteFile(marker+".continue", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	started := func() bool {
		task := f.task(t, "t2")
		db, err := store.OpenReadOnly(f.home)
		if err != nil {
			return false
		}
		defer db.Close()
		_, err = db.ActionByTask(context.Background(), task.ID)
		return task.Launches == 1 && store.IsNotFound(err)
	}
	if !waitForCondition(60*time.Second, started) {
		t.Fatalf("detached start did not launch the Worker: %#v", f.task(t, "t2"))
	}
	f.waitState(t, "t2", stateWorking)
}

// TestInterruptedQueuedStartIsCleanedUp crashes the start right after Posse
// opened t2's pane, which then holds only its own shell. Recovery fails t2 with
// a visible reason, closes that pane and releases the Sandbox.
func TestInterruptedQueuedStartIsCleanedUp(t *testing.T) {
	t.Parallel()
	f := newQueuedAdmissionFixture(t)
	f.freeSlot(t)
	crash := exec.Command(f.binary, "status")
	crash.Dir, crash.Env = f.repo, setEnv(f.leadEnv, "POSSE_INTENT_CRASH_AT", "start:after:pane.record")
	_, _ = crash.CombinedOutput()
	startFixtureDaemon(t, f.binary, f.repo, f.leadEnv)
	f.waitState(t, "t2", stateFailed)
	list := runPosse(t, f.binary, f.repo, f.leadEnv, "status")
	crashed := f.task(t, "t2")
	if crashed.PaneID == "" || crashed.Launches != 0 {
		t.Fatalf("start did not crash after opening its pane: %#v", crashed)
	}
	for _, unwanted := range []string{"cleanup failed", "release failed", "shutdown failed"} {
		if strings.Contains(list, unwanted) || strings.Contains(runPosse(t, f.binary, f.repo, f.leadEnv, "status", "t2"), unwanted) {
			t.Fatalf("cleanup of the shell-only pane failed (%q): %s", unwanted, list)
		}
	}
	show := runPosse(t, f.binary, f.repo, f.leadEnv, "status", "t2")
	if !strings.Contains(show, "reason: start was interrupted before its Worker started") {
		t.Fatalf("show omitted the recorded failure reason: %s", show)
	}
	for _, pane := range f.snapshot(t).Panes {
		if pane.PaneID == crashed.PaneID {
			t.Fatalf("pane %s Posse opened is still open", pane.PaneID)
		}
	}
	if crashed.WorktreePath != "" {
		t.Fatalf("failed start retained %q", crashed.WorktreePath)
	}
}

// TestShowFullRendersBriefInputsAsText expects frozen Brief inputs as readable
// text, not as a decimal byte array.
func TestShowFullRendersBriefInputsAsText(t *testing.T) {
	t.Parallel()
	f := newQueuedAdmissionFixture(t)
	show := runPosse(t, f.binary, f.repo, f.leadEnv, "status", "t2", "--full")
	if !strings.Contains(show, "title: Queued worker") || strings.Contains(show, "bytes[") {
		t.Fatalf("show --full did not render the Brief input as text: %s", show)
	}
}
