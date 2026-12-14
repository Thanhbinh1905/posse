//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

func workerWorkspaceLabelForE2E(task store.Task) string {
	name := task.ShortName
	id := "t" + strconv.Itoa(task.Seq)
	if name == "" {
		name = task.Title
	}
	if name == id || strings.HasSuffix(name, "-"+id) {
		return "└ " + name
	}
	return "└ " + name + "-" + id
}

func TestRepositoryWorkersUseLabeledWorkspacesAndTeardownIsScoped(t *testing.T) {
	t.Parallel()
	f := newWorkerTabsFixture(t)
	first := f.start(t, "t1", "Native first", "native-first")
	second := f.start(t, "t2", "Native second", "native-second")
	snapshot := f.snapshot(t)
	t.Logf("Herdr layout after Worker launches: %#v", snapshot)
	lead, found := findLeadInSnapshot(snapshot)
	if !found {
		t.Fatal("Lead pane is missing")
	}
	if snapshot.FocusedPaneID != f.leadPaneID {
		t.Fatalf("Worker start stole focus: %s", snapshot.FocusedPaneID)
	}
	for _, task := range []store.Task{first, second} {
		if task.HerdrWorkspaceID == lead.WorkspaceID {
			t.Fatalf("Worker %d opened as a Lead tab: task=%#v Lead=%#v", task.Seq, task, lead)
		}
		var child *herdr.Workspace
		for i := range snapshot.Workspaces {
			workspace := &snapshot.Workspaces[i]
			if workspace.WorkspaceID == task.HerdrWorkspaceID {
				child = workspace
			}
		}
		if child == nil || child.Label != workerWorkspaceLabelForE2E(task) || child.Worktree.IsLinkedWorktree {
			t.Fatalf("Worker %d is not a plain labeled workspace for its Sandbox: task=%#v workspaces=%#v", task.Seq, task, snapshot.Workspaces)
		}
		f.assertWorkerTab(t, snapshot, task)
	}

	f.fail(t, "t1")
	f.exitWorker(t, "t1")
	output := runPosse(t, f.binary, f.repo, f.leadEnv, "teardown", "t1", "--discard", "--user-approved", "User approved the child teardown test")
	if !strings.Contains(output, "torn-down") {
		t.Fatalf("Teardown failed: %s", output)
	}
	snapshot = f.snapshot(t)
	t.Logf("Herdr layout after t1 Teardown: %#v", snapshot)
	f.assertAlive(t, snapshot, f.leadPaneID, second.PaneID)
	f.assertGone(t, snapshot, first.PaneID)
	for _, workspace := range snapshot.Workspaces {
		if workspace.WorkspaceID == first.HerdrWorkspaceID {
			t.Fatalf("Teardown left the Worker child open: %#v", workspace)
		}
	}
	if _, found := findLeadInSnapshot(snapshot); !found {
		t.Fatal("Teardown closed the Lead")
	}
	f.fail(t, "t2")
	f.exitWorker(t, "t2")
	runPosse(t, f.binary, f.repo, f.leadEnv, "relaunch", "t2")
	f.waitState(t, "t2", store.StateWorking)
	relaunched := f.task(t, "t2")
	relaunchSnapshot := f.snapshot(t)
	var relaunchedWorkspace *herdr.Workspace
	for i := range relaunchSnapshot.Workspaces {
		if relaunchSnapshot.Workspaces[i].WorkspaceID == relaunched.HerdrWorkspaceID {
			relaunchedWorkspace = &relaunchSnapshot.Workspaces[i]
		}
	}
	if relaunchedWorkspace == nil || relaunchedWorkspace.Label != workerWorkspaceLabelForE2E(relaunched) || relaunchedWorkspace.Worktree.IsLinkedWorktree {
		t.Fatalf("relaunch did not move the Worker to a plain workspace: task=%#v workspace=%#v", relaunched, relaunchedWorkspace)
	}
	f.waitSessionPersisted(t)
	beforeRestart := f.task(t, "t2")
	killServer(t, f.server)
	f.server = startServer(t, f.client)
	runPosse(t, f.binary, f.repo, f.env, "up", "--all")
	f.waitState(t, "t2", store.StateWorking)
	restored := f.task(t, "t2")
	if restored.Launches <= beforeRestart.Launches {
		t.Fatalf("restart did not restore the Worker: before=%#v after=%#v", beforeRestart, restored)
	}
	var restoredChild *herdr.Workspace
	restoredSnapshot := f.snapshot(t)
	for i := range restoredSnapshot.Workspaces {
		workspace := &restoredSnapshot.Workspaces[i]
		if workspace.WorkspaceID == restored.HerdrWorkspaceID {
			restoredChild = workspace
		}
	}
	if restoredChild == nil || restoredChild.Label != workerWorkspaceLabelForE2E(restored) || restoredChild.Worktree.IsLinkedWorktree {
		t.Fatalf("restart did not restore the Worker as a plain labeled workspace: task=%#v child=%#v", restored, restoredChild)
	}
}

func TestLegacyLinkedWorkerChildTearsDownWithoutClosingLeadOrSibling(t *testing.T) {
	t.Parallel()
	f := newWorkerTabsFixture(t)
	legacy := f.start(t, "t1", "Legacy linked Worker", "legacy-linked")
	sibling := f.start(t, "t2", "Sibling tab Worker", "sibling-tab")
	f.fail(t, "t1")
	f.exitWorker(t, "t1")
	oldTab := tabOf(t, f.snapshot(t), legacy.PaneID)
	if _, err := f.client.Call(context.Background(), "tab.close", map[string]any{"tab_id": oldTab}); err != nil {
		t.Fatalf("close exited tab before migrating legacy fixture: %v", err)
	}
	mirror := filepath.Join(f.home, "mirrors", "shop", "shop.git")
	gitTest(t, f.env, f.repo, "fetch", mirror, legacy.Branch+":"+legacy.Branch)
	gitTest(t, f.env, mirror, "worktree", "remove", "--force", legacy.WorktreePath)
	legacy.WorktreePath = filepath.Join(f.home, "pool", "shop", "sandbox-1")
	gitTest(t, f.env, f.repo, "worktree", "add", legacy.WorktreePath, legacy.Branch)
	legacyDB, err := store.Open(f.home)
	if err != nil {
		t.Fatal(err)
	}
	defer legacyDB.Close()
	if _, err := legacyDB.ExecContext(context.Background(), `UPDATE mounts SET path=? WHERE id=?`, legacy.WorktreePath, legacy.SandboxID); err != nil {
		t.Fatal(err)
	}
	if err := legacyDB.UpdateTaskSandboxPath(context.Background(), legacy.ID, legacy.SandboxID, legacy.WorktreePath); err != nil {
		t.Fatal(err)
	}
	raw, err := f.client.Call(context.Background(), "worktree.open", map[string]any{
		"workspace_id": f.leadWorkspaceID, "path": legacy.WorktreePath, "label": legacy.ShortName, "focus": false,
	})
	if err != nil {
		t.Fatalf("recreate legacy linked Worker workspace: %v", err)
	}
	var opened struct {
		Workspace struct {
			WorkspaceID string `json:"workspace_id"`
		} `json:"workspace"`
		RootPane struct {
			PaneID string `json:"pane_id"`
		} `json:"root_pane"`
	}
	if err := json.Unmarshal(raw, &opened); err != nil || opened.Workspace.WorkspaceID == "" || opened.RootPane.PaneID == "" {
		t.Fatalf("legacy linked Worker response = %s: %v", raw, err)
	}
	if _, err := f.client.Call(context.Background(), "pane.rename", map[string]any{"pane_id": opened.RootPane.PaneID, "label": legacy.PaneLabel}); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(f.home)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateTaskWorkspace(context.Background(), legacy.ID, opened.Workspace.WorkspaceID, opened.RootPane.PaneID); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	_ = db.Close()
	// Herdr removes the child's shell when its last tab closes. Posse must still
	// finish legacy Teardown without closing the Lead or the sibling tab.
	if _, err := f.client.Call(context.Background(), "workspace.close", map[string]any{"workspace_id": opened.Workspace.WorkspaceID}); err != nil {
		t.Fatalf("close only the legacy child workspace: %v", err)
	}
	output := runPosse(t, f.binary, f.repo, f.leadEnv, "teardown", "t1", "--discard", "--user-approved", "User approved the legacy linked-child teardown test")
	if !strings.Contains(output, "torn-down") {
		t.Fatalf("legacy linked-child Teardown failed: %s", output)
	}
	snapshot := f.snapshot(t)
	f.assertAlive(t, snapshot, f.leadPaneID, sibling.PaneID)
	f.assertGone(t, snapshot, opened.RootPane.PaneID)
	if _, found := findLeadInSnapshot(snapshot); !found {
		t.Fatal("legacy linked-child Teardown closed the Lead")
	}
}

func assertNativeWorkerWorkspaceSidebar(t *testing.T, f *workerTabsFixture, names ...string) []byte {
	t.Helper()
	if _, err := exec.LookPath("script"); err != nil {
		t.Log("script unavailable; snapshot still verifies the workspace layout")
		return nil
	}
	var output []byte
	for attempt := 0; attempt < 3; attempt++ {
		cmd := exec.Command("script", "-q", "-c", "stty rows 45 cols 160; timeout 4 herdr", "/dev/null")
		cmd.Env = setEnv(f.env, "HERDR_SOCKET_PATH", herdr.IsolatedTestSocketPath(f.root))
		cmd.Env = setEnv(cmd.Env, "TERM", "xterm-256color")
		cmd.Dir = f.repo
		input, keepOpen, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		cmd.Stdin = input // An EOF would type Ctrl-D into the active pane.
		output, err = cmd.CombinedOutput()
		_ = input.Close()
		_ = keepOpen.Close()
		if err != nil && !strings.Contains(err.Error(), "exit status 124") {
			t.Fatalf("attach isolated client: %v: %q", err, output)
		}
		if bytes.Contains(output, []byte("Lead:shop")) {
			break
		}
	}
	for _, name := range append([]string{"Lead:shop"}, names...) {
		if !bytes.Contains(output, []byte(name)) {
			log, _ := os.ReadFile(filepath.Join(f.root, "xdg", "herdr", "herdr-client.log"))
			t.Fatalf("Herdr client did not render %q after retries; output tail: %q client log tail: %q", name, output[max(0, len(output)-4000):], log[max(0, len(log)-2500):])
		}
	}
	return output
}

func findLeadInSnapshot(snap herdr.Snapshot) (herdr.Pane, bool) {
	for _, p := range snap.Panes {
		if p.Label == "posse:shop:lead" && p.Agent != "" {
			return p, true
		}
	}
	return herdr.Pane{}, false
}
