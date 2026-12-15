//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/store"
)

// pauseCommand holds a real CLI process after a durable intent step. Only the
// isolated fixture gets the test pause; the User's Herdr session is untouched.
func pauseCommand(t *testing.T, f *workerTabsFixture, point string, action func(), args ...string) (string, error) {
	t.Helper()
	marker := filepath.Join(f.root, "intent-pause")
	env := setEnv(f.leadEnv, "POSSE_INTENT_PAUSE_AT", point)
	env = setEnv(env, "POSSE_INTENT_PAUSE_FILE", marker)
	cmd := exec.Command(f.binary, args...)
	cmd.Env, cmd.Dir = env, f.repo
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = os.WriteFile(marker+".continue", nil, 0o600)
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	if !waitForCondition(20*time.Second, func() bool { _, err := os.Stat(marker); return err == nil }) {
		t.Fatalf("%v did not pause at %s: %q", args, point, output.String())
	}
	action()
	if err := os.WriteFile(marker+".continue", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	err := cmd.Wait()
	return output.String(), err
}

func closeWorkerGroup(t *testing.T, f *workerTabsFixture) {
	t.Helper()
	if _, err := f.client.Call(context.Background(), "workspace.close", map[string]any{"workspace_id": f.leadWorkspaceID, "close_group": true}); err != nil {
		t.Fatal(err)
	}
	if _, present := findLeadInSnapshot(f.snapshot(t)); present {
		t.Fatal("group close kept the Lead")
	}
}

func restoreWorkerGroup(t *testing.T, f *workerTabsFixture) {
	t.Helper()
	runPosse(t, f.binary, f.repo, f.env, "up", "--all")
	if !waitForCondition(20*time.Second, func() bool { _, found := findLeadInSnapshot(f.snapshot(t)); return found }) {
		t.Fatal("Lead was not recovered after group close")
	}
}

func TestGroupCloseDuringStartRecoversLeadAndSandbox(t *testing.T) {
	t.Parallel()
	f := newWorkerTabsFixture(t)
	brief := filepath.Join(f.root, "group-start.md")
	if err := os.WriteFile(brief, []byte("---\ntype: change\ntitle: Group start\ndone_when: test finishes\n---\nWait.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	output, err := pauseCommand(t, f, "start:after:pane.record", func() { closeWorkerGroup(t, f) }, "start", "--brief", brief, "--name", "group-start")
	if err == nil {
		if !strings.Contains(output, "state: working") {
			t.Fatalf("start succeeded without a working Task: %s", output)
		}
	} else if !strings.Contains(output, `"pane_not_found"`) || !strings.Contains(output, ",true,") || !strings.Contains(output, "posse up --all") {
		t.Fatalf("start failed without a recoverable pane-close error: %s %v", output, err)
	}
	restoreWorkerGroup(t, f)
	task := f.task(t, "t1")
	if task.State != store.StateWorking && task.State != store.StateFailed && task.State != store.StateLost {
		t.Fatalf("interrupted start left Task in unexpected state %s", task.State)
	}
	if task.SandboxID != 0 {
		worktrees := gitTest(t, f.env, filepath.Join(f.home, "mirrors", "shop", "shop.git"), "worktree", "list", "--porcelain")
		if !strings.Contains(worktrees, "worktree "+task.WorktreePath+"\n") {
			t.Fatalf("held Worker Sandbox lost its worktree: %s", worktrees)
		}
	} else if task.State == store.StateWorking {
		t.Fatal("working Task lost its Sandbox")
	}
	// Recovery can move the Lead to a different workspace. Close that
	// isolated group so its panes do not outlive the fixture server.
	lead, found := findLeadInSnapshot(f.snapshot(t))
	if !found {
		t.Fatal("recovered Lead pane missing before cleanup")
	}
	if _, err := f.client.Call(context.Background(), "workspace.close", map[string]any{"workspace_id": lead.WorkspaceID, "close_group": true}); err != nil {
		t.Fatalf("close recovered group: %v", err)
	}
	if _, present := findLeadInSnapshot(f.snapshot(t)); present {
		t.Fatal("recovered group still holds the Lead after close")
	}
}

func TestGroupCloseDuringRelaunchRestoresLeadAndWorker(t *testing.T) {
	t.Parallel()
	f := newWorkerTabsFixture(t)
	before := f.start(t, "t1", "Group relaunch", "group-relaunch")
	f.fail(t, "t1")
	output, commandErr := pauseCommand(t, f, "relaunch:after:pane.label", func() { closeWorkerGroup(t, f) }, "relaunch", "t1")
	if commandErr == nil {
		if !strings.Contains(output, "t1") {
			t.Fatalf("relaunch succeeded without reporting Task t1: %s", output)
		}
	} else if (!strings.Contains(output, `"agent_pane_not_found"`) && !strings.Contains(output, `"pane_not_found"`)) || !strings.Contains(output, ",true,") || !strings.Contains(output, "posse up --all") {
		t.Fatalf("relaunch failed without a recoverable pane-close error: %s %v", output, commandErr)
	}
	restoreWorkerGroup(t, f)
	after := f.task(t, "t1")
	if after.SandboxID != before.SandboxID {
		t.Fatalf("relaunch lost held Sandbox: before=%#v after=%#v", before, after)
	}
	if after.State != store.StateWorking && after.State != store.StateFailed && after.State != store.StateLost {
		t.Fatalf("interrupted relaunch left Task in unexpected state %s", after.State)
	}
	if after.State == store.StateFailed || after.State == store.StateLost {
		lead, found := findLeadInSnapshot(f.snapshot(t))
		if !found {
			t.Fatal("recovered Lead pane missing")
		}
		leadEnv := setEnv(f.leadEnv, "HERDR_PANE_ID", lead.PaneID)
		leadEnv = setEnv(leadEnv, "HERDR_WORKSPACE_ID", lead.WorkspaceID)
		leadEnv = setEnv(leadEnv, "HERDR_TAB_ID", lead.TabID)
		runPosse(t, f.binary, f.repo, leadEnv, "relaunch", "t1")
	}
	f.waitState(t, "t1", store.StateWorking)
}

func TestGroupCloseDuringTeardownRestoresSurvivingWorker(t *testing.T) {
	t.Parallel()
	f := newWorkerTabsFixture(t)
	first := f.start(t, "t1", "Group teardown", "group-teardown")
	second := f.start(t, "t2", "Surviving worker", "surviving-worker")
	f.fail(t, "t1")
	f.exitWorker(t, "t1")
	if _, err := f.client.Call(context.Background(), "pane.close", map[string]any{"pane_id": first.PaneID}); err != nil {
		t.Fatalf("close the exited Task pane before discard: %v", err)
	}
	output, err := pauseCommand(t, f, "teardown:after:panes.close", func() {
		closeWorkerGroup(t, f)
		// Repository Workers have independent workspaces outside the Lead group.
		if _, err := f.client.Call(context.Background(), "workspace.close", map[string]any{"workspace_id": second.HerdrWorkspaceID}); err != nil {
			t.Fatalf("close surviving Task's workspace: %v", err)
		}
	}, "teardown", "t1", "--discard", "--user-approved", "Test approved teardown")
	if err != nil {
		t.Fatalf("teardown after group close: %s %v", output, err)
	}
	restoreWorkerGroup(t, f)
	if state := f.task(t, "t1").State; state != store.StateTornDown {
		t.Fatalf("teardown state = %s", state)
	}
	assertSandboxUnlocked(t, f.env, f.repo, first.WorktreePath)
	if !waitForCondition(20*time.Second, func() bool { return f.task(t, "t2").Launches > second.Launches }) {
		t.Fatal("surviving Worker was not recovered")
	}
}
