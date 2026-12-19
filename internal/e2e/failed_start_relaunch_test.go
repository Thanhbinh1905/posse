//go:build e2e

package e2e

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/store"
)

// A failed or lost Worker raises no Decision: the Lead relaunches or closes it.
func requireNoDecision(t *testing.T, f *intentProjectFixture) {
	t.Helper()
	var decisions []store.Decision
	if err := f.openDB(t, func(db *store.DB) error {
		var err error
		decisions, err = db.Decisions(context.Background(), f.project.ID, true)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(decisions) != 0 {
		t.Fatalf("failed Task raised Decisions %#v", decisions)
	}
}

// A start that failed before launch released its Sandbox. The Task never ran,
// so `posse relaunch` starts a Worker on a fresh Sandbox.
func TestFailedStartRelaunchAcquiresFreshSandbox(t *testing.T) {
	h := newIntentCLIHarness(t)
	f := h.newProject(t, "failed-start-relaunch")
	brief := filepath.Join(f.root, "brief.md")
	if err := os.WriteFile(brief, []byte("---\ntype: change\ntitle: Failed start\ndone_when: the Worker launches\n---\nCreate a small change.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, out := f.run(t, "start:after:task.create", "start", "--brief", brief, "--name", "failed-start"); code != 86 {
		t.Fatalf("start did not crash after task creation: %d %s", code, out)
	}
	f.resumeActions(t)
	if code, out := f.run(t, "", "status"); code != 0 {
		t.Fatalf("list: %d %s", code, out)
	}
	var task store.Task
	if err := f.openDB(t, func(db *store.DB) error {
		var err error
		task, err = db.Task(context.Background(), f.project.ID, "t1")
		if err != nil {
			return err
		}
		sandboxes, err := db.Sandboxes(context.Background(), f.project.ID)
		if err == nil && len(sandboxes) != 0 {
			t.Errorf("failed start still holds Sandboxes: %#v", sandboxes)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if legacyState(task) != stateFailed {
		t.Fatalf("Task state = %s, want failed", task.State)
	}
	requireNoDecision(t, f)
	if code, out := f.run(t, "", "relaunch", "t1"); code != 0 {
		t.Fatalf("relaunch: %d %s", code, out)
	}
	if err := f.openDB(t, func(db *store.DB) error {
		after, err := db.Task(context.Background(), f.project.ID, "t1")
		if err != nil {
			return err
		}
		sandbox, err := db.SandboxByTask(context.Background(), after.ID)
		if err != nil {
			return err
		}
		if legacyState(after) != stateWorking || after.Launches != 1 || after.PaneID == "" || sandbox.State != "held" || after.WorktreePath != sandbox.Path {
			t.Errorf("relaunched Task = state %s launches %d pane %q worktree %q sandbox %#v", after.State, after.Launches, after.PaneID, after.WorktreePath, sandbox)
		}
		intents, err := db.Actions(context.Background(), f.project.ID)
		if err == nil && len(intents) != 0 {
			t.Errorf("relaunch left %d intent(s)", len(intents))
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(f.home, "projects", f.project.Name, "tasks", "t1", "launch.md")); err != nil {
		t.Fatalf("relaunch wrote no launch Brief: %v", err)
	}
}

// A Task that already ran and lost its Sandbox has work that relaunch cannot
// restore: relaunch refuses clearly.
func TestFailedTaskWithPriorWorkAndNoSandboxCannotRelaunch(t *testing.T) {
	h := newIntentCLIHarness(t)
	f := h.newProject(t, "prior-work-no-sandbox")
	if _, err := f.addChangeTask(t, stateFailed); err != nil {
		t.Fatal(err)
	}
	if err := f.openDB(t, func(db *store.DB) error {
		sandbox, err := db.SandboxByTask(context.Background(), f.taskDBID)
		if err != nil {
			return err
		}
		if err := db.BeginSandboxRelease(context.Background(), sandbox.ID, f.taskDBID); err != nil {
			return err
		}
		if err := db.FinishSandboxRelease(context.Background(), sandbox.ID, f.taskDBID); err != nil {
			return err
		}
		_, err = db.CreateNotice(context.Background(), store.Notice{ProjectID: f.project.ID, TaskID: f.taskDBID, Kind: "task_failed", Summary: "t1 failed", DataJSON: `{}`})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if code, out := f.run(t, "", "status"); code != 0 {
		t.Fatalf("list: %d %s", code, out)
	}
	requireNoDecision(t, f)
	code, out := f.run(t, "", "relaunch", "t1")
	if code == 0 || !strings.Contains(out, "relaunch_sandbox_missing") || !strings.Contains(out, "prior work") {
		t.Fatalf("relaunch should refuse with a clear error: %d %s", code, out)
	}
}
