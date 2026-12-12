//go:build e2e && linux

package e2e

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/app"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

type teardownPaneGoneAdapter struct {
	*herdr.Client
	paneID   string
	paneGone func()
}

func (adapter *teardownPaneGoneAdapter) Snapshot(ctx context.Context) (herdr.Snapshot, error) {
	snapshot, err := adapter.Client.Snapshot(ctx)
	if err != nil {
		return snapshot, err
	}
	for _, pane := range snapshot.Panes {
		if pane.PaneID == adapter.paneID {
			return snapshot, nil
		}
	}
	adapter.paneGone()
	return snapshot, nil
}

func markTaskReported(t *testing.T, f *workerTabsFixture, task store.Task) {
	t.Helper()
	db, err := store.Open(f.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	if err := db.Transition(ctx, task.ID, store.StateWorking, store.StateDone, "worker", "E2E marks the completed Worker done"); err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, task.ID, store.StateDone, store.StateReported, "cli", "E2E records the completed Worker report"); err != nil {
		t.Fatal(err)
	}
}

func TestDiscardTeardownIntentWinsAgainstLostDetector(t *testing.T) {
	f := newWorkerTabsFixture(t)
	task := f.start(t, "t1", "Discard race", "discard-race")
	// Reproduce a legacy Task pane in the Lead workspace, where absence is
	// immediately actionable rather than protected by grouped-Worker grace.
	db, err := store.Open(f.home)
	if err != nil {
		t.Fatal(err)
	}
	project, err := db.ProjectByID(context.Background(), f.projectID)
	if err == nil {
		_, err = db.ExecContext(context.Background(), `UPDATE tasks SET herdr_workspace_id=? WHERE id=?`, project.HerdrWorkspaceID, task.ID)
	}
	if closeErr := db.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatal(err)
	}

	closeEntered := make(chan struct{})
	releaseClose := make(chan struct{})
	var closeOnce, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseClose) }) }
	adapter := &teardownPaneGoneAdapter{Client: f.client, paneID: task.PaneID}
	adapter.paneGone = func() {
		closeOnce.Do(func() { close(closeEntered) })
		<-releaseClose
	}
	for _, entry := range f.leadEnv {
		key, value, ok := strings.Cut(entry, "=")
		if ok {
			t.Setenv(key, value)
		}
	}
	t.Chdir(f.repo)
	cli := app.New(f.home, adapter).CLI()
	var output bytes.Buffer
	cli.Out, cli.ErrOut = &output, &output
	type teardownResult struct {
		code   int
		output string
	}
	teardownDone := make(chan teardownResult, 1)
	go func() {
		code := cli.Run([]string{"teardown", "t1", "--discard", "--user-approved", "User approved this discard"})
		teardownDone <- teardownResult{code: code, output: output.String()}
	}()
	defer release()
	select {
	case <-closeEntered:
	case result := <-teardownDone:
		t.Fatalf("discard returned before the pane-close boundary: code=%d output=%s", result.code, result.output)
	case <-time.After(10 * time.Second):
		t.Fatal("discard did not reach the pane-close boundary")
	}

	// Reconcile from a second real CLI while the admitted Teardown has closed
	// the pane but has not yet transitioned the Task to torn-down.
	closedSnapshot, err := f.client.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, pane := range closedSnapshot.Panes {
		if pane.PaneID == task.PaneID {
			t.Fatalf("pane %s still exists at the Teardown boundary", task.PaneID)
		}
	}
	command := exec.Command(f.binary, "list")
	command.Dir, command.Env = f.repo, f.leadEnv
	listOutput, listErr := command.CombinedOutput()
	if listErr != nil {
		t.Fatalf("concurrent posse list: %v\n%s", listErr, listOutput)
	}
	if current := f.task(t, "t1"); current.State != store.StateWorking {
		t.Fatalf("lost detector changed Task state during admitted discard: %s", current.State)
	}
	db, err = store.Open(f.home)
	if err != nil {
		t.Fatal(err)
	}
	notices, err := db.Notices(context.Background(), f.projectID, false)
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	decisions, err := db.Decisions(context.Background(), f.projectID, true)
	_ = db.Close()
	if err != nil {
		t.Fatal(err)
	}
	for _, notice := range notices {
		if notice.TaskID == task.ID && notice.Kind == "task_lost" {
			t.Fatalf("lost detector raised task_lost during admitted discard: %#v", notice)
		}
	}
	for _, decision := range decisions {
		if decision.TaskID == task.ID && decision.Kind == "recovery" {
			t.Fatalf("lost detector raised a recovery Decision during admitted discard: %#v", decision)
		}
	}

	release()
	select {
	case result := <-teardownDone:
		if result.code != 0 || !strings.Contains(result.output, "torn-down") {
			t.Fatalf("first discard did not complete after the close race: code=%d output=%s", result.code, result.output)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("discard did not finish after releasing the pane-close boundary")
	}
	if current := f.task(t, "t1"); current.State != store.StateTornDown {
		t.Fatalf("Task state after discard = %s", current.State)
	}
}

func TestTeardownKeepsSandboxHeldUntilDetachedSSHControlPersistExits(t *testing.T) {
	f := newWorkerTabsFixture(t)
	task := f.start(t, "t1", "Preserve SSH ControlPersist", "ssh-controlpersist")
	markTaskReported(t, f, task)
	f.exitWorker(t, "t1")

	command := exec.Command("bash", "-c", `exec -a ssh bash -c "(cd /; exec sleep 120) & wait" -o ControlPersist=yes host`)
	command.Dir = task.WorktreePath
	command.Env = setEnv(f.env, "POSSE_TASK_ID", task.ContainmentMarker)
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	masterPID := command.Process.Pid
	defer func() {
		if command.Process != nil {
			_ = syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
			_ = command.Wait()
		}
	}()
	var cmdline []byte
	var cmdlineErr error
	if !waitForCondition(5*time.Second, func() bool {
		cmdline, cmdlineErr = os.ReadFile(filepath.Join("/proc", strconv.Itoa(masterPID), "cmdline"))
		return cmdlineErr == nil && strings.Contains(string(cmdline), "ControlPersist=yes")
	}) {
		t.Fatalf("fixture does not look like a ControlPersist daemon: %q %v", cmdline, cmdlineErr)
	}
	if _, _, err := store.ProcessIdentityForPID(masterPID); err != nil {
		t.Fatalf("read detached SSH ControlPersist process identity: %v", err)
	}

	teardown := exec.Command(f.binary, "teardown", "t1")
	teardown.Dir, teardown.Env = f.repo, f.leadEnv
	outputBytes, teardownErr := teardown.CombinedOutput()
	output := string(outputBytes)
	if teardownErr == nil || !strings.Contains(output, "teardown_incomplete") || !strings.Contains(output, strconv.Itoa(masterPID)) || !strings.Contains(strings.ToLower(output), "controlpersist") {
		t.Fatalf("Teardown should preserve the detached SSH daemon and hold its Sandbox with a PID-specific reason: err=%v output=%s", teardownErr, output)
	}
	if _, _, err := store.ProcessIdentityForPID(masterPID); err != nil {
		t.Fatalf("Teardown stopped the shared SSH daemon: %v", err)
	}
	if taskAfter := f.task(t, "t1"); taskAfter.State != store.StateReported {
		t.Fatalf("blocked Teardown changed Task state to %s", taskAfter.State)
	}
	db, err := store.Open(f.home)
	if err != nil {
		t.Fatal(err)
	}
	sandboxes, err := db.Sandboxes(context.Background(), f.projectID)
	notices, noticeErr := db.Notices(context.Background(), f.projectID, false)
	_ = db.Close()
	if err != nil || len(sandboxes) != 1 || sandboxes[0].State != "held" || sandboxes[0].TaskID != task.ID {
		t.Fatalf("Sandbox released while its SSH daemon still used it: %#v %v", sandboxes, err)
	}
	blocked := false
	for _, notice := range notices {
		lowerSummary := strings.ToLower(notice.Summary)
		blocked = blocked || (notice.TaskID == task.ID && notice.Kind == "teardown_blocked" &&
			strings.Contains(notice.Summary, strconv.Itoa(masterPID)) &&
			strings.Contains(lowerSummary, "controlpersist") &&
			strings.Contains(lowerSummary, "stop the listed processes") &&
			strings.Contains(lowerSummary, "retry teardown"))
	}
	if noticeErr != nil || !blocked {
		t.Fatalf("missing actionable Notice for the preserved SSH daemon: %#v %v", notices, noticeErr)
	}

	if err := syscall.Kill(-masterPID, syscall.SIGKILL); err != nil && err != syscall.ESRCH {
		t.Fatalf("stop test-owned SSH ControlPersist fixture: %v", err)
	}
	if err := command.Wait(); err == nil {
		t.Fatal("SSH ControlPersist fixture exited without a signal")
	}
	command.Process = nil
	if !waitForCondition(5*time.Second, func() bool {
		_, _, err := store.ProcessIdentityForPID(masterPID)
		return err != nil
	}) {
		t.Fatal("detached SSH ControlPersist fixture survived cleanup")
	}
	if output := runPosse(t, f.binary, f.repo, f.leadEnv, "teardown", "t1"); !strings.Contains(output, "torn-down") {
		t.Fatalf("Teardown retry did not release the Sandbox after the daemon exited: %s", output)
	}

	reused := f.start(t, "t2", "Reuse released Sandbox", "reuse-released-sandbox")
	if filepath.Clean(reused.WorktreePath) != filepath.Clean(task.WorktreePath) {
		t.Fatalf("next Task got Sandbox %s, want released Sandbox %s", reused.WorktreePath, task.WorktreePath)
	}
	markTaskReported(t, f, reused)
	f.exitWorker(t, "t2")
	if output := runPosse(t, f.binary, f.repo, f.leadEnv, "teardown", "t2"); !strings.Contains(output, "torn-down") {
		t.Fatalf("next Task could not tear down the reused Sandbox: %s", output)
	}
}

func TestTeardownStopsRetainedShellByVerifiedIdentity(t *testing.T) {
	f := newWorkerTabsFixture(t)
	task := f.start(t, "t1", "Retained Worker shell", "retained-worker-shell")
	markTaskReported(t, f, task)
	f.exitWorker(t, "t1")
	shellPID := foregroundPID(t, f, task.PaneID)
	if shellPID <= 1 {
		t.Fatalf("invalid retained shell PID %d", shellPID)
	}
	output := runPosse(t, f.binary, f.repo, f.leadEnv, "teardown", "t1")
	if !strings.Contains(output, "torn-down") {
		t.Fatalf("normal Teardown did not stop the verified Worker shell: %s", output)
	}
	if !waitForCondition(5*time.Second, func() bool { return syscall.Kill(shellPID, 0) != nil }) {
		t.Fatalf("retained Worker shell PID %d survived Teardown", shellPID)
	}
	if taskAfter := f.task(t, "t1"); taskAfter.State != store.StateTornDown {
		t.Fatalf("Task state after Teardown = %s", taskAfter.State)
	}
	paneAlive := false
	for _, pane := range f.snapshot(t).Panes {
		paneAlive = paneAlive || pane.PaneID == task.PaneID
	}
	if paneAlive {
		t.Fatalf("Worker pane %s survived Teardown", task.PaneID)
	}
	if output, err := exec.Command("git", "-C", f.repo, "show-ref", "--verify", "refs/heads/"+task.Branch).CombinedOutput(); err == nil {
		t.Fatalf("finished branch survived Teardown: %s", output)
	}
	db, err := store.OpenReadOnly(f.home)
	if err != nil {
		t.Fatal(err)
	}
	sandboxes, err := db.Sandboxes(context.Background(), f.projectID)
	_ = db.Close()
	if err != nil || len(sandboxes) != 1 || sandboxes[0].State != "idle" || sandboxes[0].TaskID != 0 {
		t.Fatalf("Sandbox was not released after verified shell cleanup: %#v %v", sandboxes, err)
	}
}
