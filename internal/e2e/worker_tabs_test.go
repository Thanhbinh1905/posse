//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/confine"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

// A normal command after a Herdr restart records it and relaunches nothing;
// `posse up --all` then restores the Lead and Workers (ADR 0035).
func TestListHoldsRestartUntilUpAll(t *testing.T) {
	fixture := newWorkerTabsFixture(t)
	before := fixture.start(t, "t1", "Tabs missing hook", "tabs-missing-hook")
	db, err := store.OpenReadOnly(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	oldGeneration, err := db.ProjectServerStartedAt(context.Background(), fixture.projectID)
	_ = db.Close()
	if err != nil || oldGeneration == "" {
		t.Fatalf("Project had no recorded generation before restart: %q, %v", oldGeneration, err)
	}
	killServer(t, fixture.server)
	fixture.server = startServer(t, fixture.client)
	newGeneration := fixture.snapshot(t).ServerStartedAt
	if newGeneration == oldGeneration {
		t.Fatalf("Herdr generation did not change: %q", newGeneration)
	}
	runPosse(t, fixture.binary, fixture.repo, fixture.env, "list")
	if current := fixture.task(t, "t1"); current.Launches != before.Launches || current.State != store.StateWorking {
		t.Fatalf("list relaunched or changed the Worker after a Herdr restart: before=%#v after=%#v", before, current)
	}
	if _, found := findLeadInSnapshot(fixture.snapshot(t)); found {
		t.Fatal("list restarted the Lead after a Herdr restart")
	}
	db, err = store.OpenReadOnly(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	notices, err := db.UndeliveredNotices(context.Background(), fixture.projectID)
	held, heldErr := db.ProjectServerStartedAt(context.Background(), fixture.projectID)
	_ = db.Close()
	restoreNotices := 0
	for _, notice := range notices {
		if notice.Kind == "restore_needed" && strings.Contains(notice.Summary, "posse up --all") {
			restoreNotices++
		}
	}
	if err != nil || heldErr != nil || restoreNotices != 1 || held != oldGeneration {
		t.Fatalf("held restart: restore_needed=%d generation=%q want %q notices=%#v err=%v %v", restoreNotices, held, oldGeneration, notices, err, heldErr)
	}
	output := runPosse(t, fixture.binary, fixture.repo, fixture.env, "up", "--all")
	after := fixture.task(t, "t1")
	if after.Launches != before.Launches+1 || after.AgentName == before.AgentName {
		t.Fatalf("up --all did not restore the Worker: before=%#v after=%#v output=%s", before, after, output)
	}
	var restored herdr.Pane
	for _, pane := range fixture.snapshot(t).Panes {
		if pane.Label == after.PaneLabel {
			restored = pane
		}
	}
	if restored.PaneID == "" || restored.PaneID != after.PaneID || restored.WorkspaceID != after.HerdrWorkspaceID || restored.CWD != after.WorktreePath {
		t.Fatalf("recovered Worker pane does not match its Task: pane=%#v task=%#v", restored, after)
	}
	recoveredSnapshot := fixture.snapshot(t)
	lead, found := findLeadInSnapshot(recoveredSnapshot)
	if !found {
		t.Fatal("recovered Lead is missing")
	}
	if after.HerdrWorkspaceID == lead.WorkspaceID {
		t.Fatalf("recovered Worker was placed in the Lead workspace: task=%#v Lead=%#v", after, lead)
	}
	foundWorkspace := false
	for _, workspace := range recoveredSnapshot.Workspaces {
		if workspace.WorkspaceID == after.HerdrWorkspaceID && workspace.Label == workerWorkspaceLabelForE2E(after) && !workspace.Worktree.IsLinkedWorktree {
			foundWorkspace = true
		}
	}
	if !foundWorkspace {
		t.Fatalf("recovered Worker lost its labeled workspace: %#v", recoveredSnapshot.Workspaces)
	}
	assertLeadSidebarPresentation(t, fixture.client, lead.WorkspaceID, lead.PaneID, "Lead:shop")
	db, err = store.OpenReadOnly(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	generation, err := db.ProjectServerStartedAt(context.Background(), fixture.projectID)
	if err != nil || generation != newGeneration {
		t.Fatalf("Project generation after command = %q, want %q: %v", generation, newGeneration, err)
	}
}

func TestTaskNamesBranchesAndLegacyRecoveryRemainIndependent(t *testing.T) {
	f := newWorkerTabsFixtureWithManualWatchOwner(t)
	ctx := context.Background()
	db, err := store.Open(f.home)
	if err != nil {
		t.Fatal(err)
	}
	project, err := db.ProjectByID(ctx, f.projectID)
	if err != nil {
		t.Fatal(err)
	}
	legacyID, err := db.CreateTask(ctx, project.ID, store.Task{Seq: 1, Type: "change", Title: "Legacy localized title", ShortName: "legacy-display", Branch: "posse/legacy-display"})
	if err == nil {
		err = db.Transition(ctx, legacyID, store.StateSpawning, store.StateFailed, "cli", "historical Task fixture")
	}
	if closeErr := db.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatal(err)
	}
	legacyShow := runPosse(t, f.binary, f.repo, f.leadEnv, "show", "t1", "--full")
	for _, expected := range []string{"legacy-display", "posse/legacy-display"} {
		if !strings.Contains(legacyShow, expected) {
			t.Fatalf("show omitted historical Task value %q: %s", expected, legacyShow)
		}
	}
	runPosse(t, f.binary, f.repo, f.env, "recover", "--rebuild")
	legacy := f.task(t, "t1")
	if legacy.ShortName != "legacy-display" || legacy.Branch != "posse/legacy-display" {
		t.Fatalf("rebuild rewrote historical Task identity: %#v", legacy)
	}
	legacyShow = runPosse(t, f.binary, f.repo, f.leadEnv, "show", "t1", "--full")
	for _, expected := range []string{"legacy-display", "posse/legacy-display"} {
		if !strings.Contains(legacyShow, expected) {
			t.Fatalf("recovered show omitted historical Task value %q: %s", expected, legacyShow)
		}
	}

	brief := filepath.Join(f.root, "localized-brief.md")
	if err := os.WriteFile(brief, []byte("---\ntype: change\ntitle: 東京の修正\ndone_when: the test tears it down\n---\nWait.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dispatch := runPosse(t, f.binary, f.repo, f.leadEnv, "dispatch", "--brief", brief)
	if !strings.Contains(dispatch, "name: task") {
		t.Fatalf("dispatch did not generate a safe name for a localized title: %s", dispatch)
	}
	start := runPosse(t, f.binary, f.repo, f.leadEnv, "start", "--brief", brief)
	for _, expected := range []string{"task: t2", "name: task", "branch: posse/t2"} {
		if !strings.Contains(start, expected) {
			t.Fatalf("start output omitted %q: %s", expected, start)
		}
	}
	f.waitState(t, "t2", store.StateWorking)
	current := f.task(t, "t2")
	if current.ShortName != "task" || current.Branch != "posse/t2" || strings.TrimSpace(gitTest(t, f.env, current.WorktreePath, "branch", "--show-current")) != current.Branch {
		t.Fatalf("localized title did not keep its generated display name separate from the Task branch: %#v", current)
	}
	currentShow := runPosse(t, f.binary, f.repo, f.leadEnv, "show", "t2")
	if !strings.Contains(currentShow, "name: task") {
		t.Fatalf("show omitted generated Task Name: %s", currentShow)
	}
	runPosse(t, f.binary, f.repo, f.env, "recover", "--rebuild")
	legacy, current = f.task(t, "t1"), f.task(t, "t2")
	if legacy.ShortName != "legacy-display" || legacy.Branch != "posse/legacy-display" || current.ShortName != "task" || current.Branch != "posse/t2" {
		t.Fatalf("recovery changed Task names or branches: legacy=%#v current=%#v", legacy, current)
	}
	f.exitWorker(t, "t2")
}

func TestFocusedWorkerLaunch(t *testing.T) {
	f := newWorkerTabsFixture(t)
	if err := os.WriteFile(filepath.Join(f.root, "focus-spawn"), []byte(""), 0o600); err != nil {
		t.Fatal(err)
	}
	brief := filepath.Join(f.root, "focused.md")
	if err := os.WriteFile(brief, []byte("---\ntype: change\ntitle: Focused worker\ndone_when: test finishes\n---\nWait.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	command := exec.Command(f.binary, "start", "--brief", brief, "--name", "focused-worker")
	command.Dir, command.Env = f.repo, f.leadEnv
	var output bytes.Buffer
	command.Stdout, command.Stderr = &output, &output
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	var paneID string
	if !waitForCondition(20*time.Second, func() bool {
		for _, pane := range f.snapshot(t).Panes {
			if pane.Label == "posse:shop:t1" {
				paneID = pane.PaneID
				return true
			}
		}
		return false
	}) {
		t.Fatal("Worker child never opened")
	}
	if _, err := f.client.Call(context.Background(), "pane.focus", map[string]any{"pane_id": paneID}); err != nil {
		t.Fatal(err)
	}
	if err := command.Wait(); err != nil {
		t.Fatalf("focused start: %v: %s", err, output.String())
	}
	if task := f.task(t, "t1"); task.State != store.StateWorking || task.SandboxID == 0 {
		t.Fatalf("focused Worker did not reach working with its Sandbox: %#v output=%s", task, output.String())
	}
	prompts, err := os.ReadFile(filepath.Join(f.root, "focused-launch-prompts"))
	if err != nil || !strings.Contains(string(prompts), "Read ") || !strings.Contains(string(prompts), "launch.md") {
		t.Fatalf("focused Worker did not receive its typed launch Brief: %q, %v", prompts, err)
	}
	if _, err := f.client.Call(context.Background(), "pane.focus", map[string]any{"pane_id": f.leadPaneID}); err != nil {
		t.Fatal(err)
	}
	focusEvent := setEnv(f.env, "HERDR_PLUGIN_EVENT_JSON", `{"event":"pane_focused","data":{"pane_id":"`+f.leadPaneID+`"}}`)
	runPosse(t, f.binary, f.repo, focusEvent, "_ingest")
	if task := f.task(t, "t1"); task.State != store.StateWorking {
		t.Fatalf("focus reconciliation changed launch state: task=%#v output=%s", task, output.String())
	}
	if task := f.task(t, "t1"); task.SandboxID == 0 || task.PaneID != paneID {
		t.Fatalf("queued launch did not use the same Sandbox and pane: %#v", task)
	}
}

func TestLegacyWorkerTabsAfterWorktreeUpgrade(t *testing.T) {
	fixture := newWorkerTabsFixture(t)
	client := fixture.client

	first := fixture.startLegacy(t, "t1", "Tabs first worker", "tabs-first-worker")
	second := fixture.startLegacy(t, "t2", "Tabs second worker", "tabs-second-worker")
	snapshot := fixture.snapshot(t)
	fixture.assertUserLayout(t, snapshot)
	fixture.assertWorkerTab(t, snapshot, first)
	fixture.assertWorkerTab(t, snapshot, second)
	fixture.assertWorkerLabels(t, snapshot, first, second)
	fixture.assertAlive(t, fixture.snapshot(t), fixture.leadPaneID)
	if tabOf(t, snapshot, first.PaneID) == tabOf(t, snapshot, second.PaneID) {
		t.Fatalf("two Workers share tab %s", tabOf(t, snapshot, first.PaneID))
	}
	if snapshot.FocusedPaneID != fixture.leadPaneID {
		t.Fatalf("start moved focus off the Lead to %s", snapshot.FocusedPaneID)
	}

	// A foreign split in the first Worker's tab survives its teardown.
	foreign := fixture.split(t, first.PaneID, fixture.root)
	// An unlabeled pane inside the second Sandbox but in a User workspace is not the Worker's pane.
	// The first teardown must not touch the second Worker's Sandbox.
	stray := fixture.split(t, fixture.userAfter.RootPane.PaneID, second.WorktreePath)
	fixture.fail(t, "t1")
	fixture.exitWorker(t, "t1")
	if _, err := client.Call(context.Background(), "pane.close", map[string]any{"pane_id": first.PaneID}); err != nil {
		t.Fatalf("close the exited Task pane without closing its foreign split: %v", err)
	}
	output := runPosse(t, fixture.binary, fixture.repo, fixture.leadEnv, "teardown", "t1", "--discard", "--user-approved", "User approved the tab teardown test")
	if !strings.Contains(output, "torn-down") {
		t.Fatalf("approved discard after closing the exited pane failed: %s", output)
	}
	snapshot = fixture.snapshot(t)
	fixture.assertUserLayout(t, snapshot)
	fixture.assertWorkerLabels(t, snapshot, second)
	fixture.assertAlive(t, snapshot, second.PaneID, foreign, fixture.leadPaneID)
	fixture.assertGone(t, snapshot, first.PaneID)

	// The User closes the second Worker's tab after its agent exits; discard must not steal focus.
	ownSplit := fixture.split(t, second.PaneID, second.WorktreePath)
	if _, err := client.Call(context.Background(), "pane.focus", map[string]any{"pane_id": second.PaneID}); err != nil {
		t.Fatal(err)
	}
	secondTab := tabOf(t, fixture.snapshot(t), second.PaneID)
	fixture.fail(t, "t2")
	fixture.exitWorker(t, "t2")
	if _, err := client.Call(context.Background(), "tab.close", map[string]any{"tab_id": secondTab}); err != nil {
		t.Fatalf("close the exited Task tab and its shell-only split: %v", err)
	}
	if _, err := client.Call(context.Background(), "pane.close", map[string]any{"pane_id": stray}); err != nil {
		t.Fatalf("close the fixture-owned split in the second Sandbox: %v", err)
	}
	focusedBeforeTeardown := fixture.snapshot(t).FocusedPaneID
	output = runPosse(t, fixture.binary, fixture.repo, fixture.leadEnv, "teardown", "t2", "--discard", "--user-approved", "User approved the focused tab teardown test")
	if !strings.Contains(output, "torn-down") {
		t.Fatalf("approved discard after closing the exited tab failed: %s", output)
	}
	snapshot = fixture.snapshot(t)
	fixture.assertUserLayout(t, snapshot)
	fixture.assertWorkerLabels(t, snapshot)
	fixture.assertGone(t, snapshot, second.PaneID, ownSplit, stray)
	fixture.assertAlive(t, snapshot, foreign)
	for _, tab := range snapshot.Tabs {
		if tab.TabID == secondTab {
			t.Fatalf("focused Worker tab %s survived teardown", secondTab)
		}
	}
	if snapshot.FocusedPaneID != focusedBeforeTeardown {
		t.Fatalf("discard changed focus from %s to %s", focusedBeforeTeardown, snapshot.FocusedPaneID)
	}
	// The foreign split has served its teardown-ownership assertion. Close this
	// fixture-owned shell before the separate Herdr restart/recovery exercise.
	if _, err := client.Call(context.Background(), "pane.close", map[string]any{"pane_id": foreign}); err != nil {
		t.Fatalf("close fixture-owned foreign split: %v", err)
	}

	// Relaunch after an upgrade uses the new child layout. Move it back to a
	// legacy tab to exercise restart and tab-scoped Teardown.
	third := fixture.startLegacy(t, "t3", "Tabs third worker", "tabs-third-worker")
	if _, err := client.Call(context.Background(), "tab.close", map[string]any{"tab_id": tabOf(t, fixture.snapshot(t), third.PaneID)}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Call(context.Background(), "pane.focus", map[string]any{"pane_id": fixture.leadPaneID}); err != nil {
		t.Fatalf("focus the Lead before list recovery: %v", err)
	}
	// Missing Worker tabs now get the same absence grace as legacy grouped
	// Workers, even while the Lead tab remains present.
	taskDB, openErr := store.Open(fixture.home)
	if openErr != nil {
		t.Fatal(openErr)
	}
	missing, taskErr := taskDB.Task(context.Background(), fixture.projectID, "t3")
	if taskErr == nil {
		taskErr = taskDB.UpdateTaskObservation(context.Background(), missing.ID, store.TaskObservation{PaneID: missing.PaneID, WorkspaceID: missing.HerdrWorkspaceID, AgentSession: missing.AgentSession, AgentSessionKind: missing.AgentSessionKind, AgentAbsentSince: time.Now().Add(-3 * time.Minute).UnixMilli(), IdleSince: missing.IdleSince, AgentServerStartedAt: missing.AgentServerStartedAt})
	}
	_ = taskDB.Close()
	if taskErr != nil {
		t.Fatal(taskErr)
	}
	fixture.reconcileUntilState(t, "t3", store.StateLost)
	runPosse(t, fixture.binary, fixture.repo, fixture.leadEnv, "relaunch", "t3")
	fixture.waitState(t, "t3", store.StateWorking)
	relaunched := fixture.moveWorkerToLegacyTab(t, fixture.task(t, "t3"))
	snapshot = fixture.snapshot(t)
	fixture.assertUserLayout(t, snapshot)
	fixture.assertWorkerTab(t, snapshot, relaunched)
	fixture.assertWorkerLabels(t, snapshot, relaunched)

	fixture.waitSessionPersisted(t)
	killServer(t, fixture.server)
	fixture.server = startServer(t, client)
	output = runPosse(t, fixture.binary, fixture.repo, fixture.env, "up", "--all")
	fixture.waitState(t, "t3", store.StateWorking)
	recovered := fixture.task(t, "t3")
	if recovered.Launches <= relaunched.Launches {
		t.Fatalf("recovery did not relaunch the Worker: before=%d after=%d output=%s", relaunched.Launches, recovered.Launches, output)
	}
	snapshot = fixture.snapshot(t)
	lead, found := findLeadInSnapshot(snapshot)
	if !found {
		t.Fatal("Lead pane disappeared after Herdr restart")
	}
	if recovered.HerdrWorkspaceID != lead.WorkspaceID {
		t.Fatalf("restored legacy Worker did not reopen in the Lead workspace: task=%#v Lead=%#v", recovered, lead)
	}
	workerTab := false
	for _, tab := range snapshot.Tabs {
		if tab.WorkspaceID == lead.WorkspaceID && tab.TabID == tabOf(t, snapshot, recovered.PaneID) {
			workerTab = true
		}
	}
	if !workerTab {
		t.Fatalf("restored legacy Worker tab is missing from the Lead workspace: task=%#v tabs=%#v", recovered, snapshot.Tabs)
	}
	db, err := store.OpenReadOnly(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	project, err := db.ProjectByName(context.Background(), "shop")
	_ = db.Close()
	if err != nil || project.LeadPaneID != lead.PaneID {
		t.Fatalf("Project Lead pane %q does not match restored pane %q: %v", project.LeadPaneID, lead.PaneID, err)
	}
	fixture.leadPaneID = lead.PaneID
	fixture.leadWorkspaceID = project.HerdrWorkspaceID
	fixture.leadEnv = setEnv(fixture.env, "HERDR_ENV", "1")
	fixture.leadEnv = setEnv(fixture.leadEnv, "HERDR_PANE_ID", lead.PaneID)
	fixture.leadEnv = setEnv(fixture.leadEnv, "HERDR_WORKSPACE_ID", project.HerdrWorkspaceID)
	fixture.leadEnv = setEnv(fixture.leadEnv, "HERDR_TAB_ID", lead.TabID)
	// A Task launched before this layout lives alone in its own workspace; it still reconciles and tears down.
	legacy := fixture.startLegacy(t, "t4", "Tabs legacy worker", "tabs-legacy-worker")
	moved, err := client.Call(context.Background(), "pane.move", map[string]any{"pane_id": legacy.PaneID, "destination": map[string]any{"type": "new_workspace", "label": "└─ Tabs legacy worker"}})
	if err != nil {
		t.Fatal(err)
	}
	var movedPane struct {
		MoveResult struct {
			Pane herdr.Pane `json:"pane"`
		} `json:"move_result"`
	}
	if err := json.Unmarshal(moved, &movedPane); err != nil || movedPane.MoveResult.Pane.PaneID == "" || movedPane.MoveResult.Pane.WorkspaceID == fixture.leadWorkspaceID {
		t.Fatalf("could not move the legacy Worker into its own workspace: %s %v", moved, err)
	}
	runPosse(t, fixture.binary, fixture.repo, fixture.env, "list")
	current := fixture.task(t, "t4")
	if current.PaneID != movedPane.MoveResult.Pane.PaneID || current.HerdrWorkspaceID != movedPane.MoveResult.Pane.WorkspaceID || current.State != store.StateWorking {
		t.Fatalf("reconcile did not follow the legacy Worker into its workspace: %#v moved=%#v", current, movedPane.MoveResult.Pane)
	}
	fixture.assertWorkerLabels(t, fixture.snapshot(t), current)
	fixture.fail(t, "t4")
	fixture.exitWorker(t, "t4")
	if _, err := client.Call(context.Background(), "workspace.close", map[string]any{"workspace_id": movedPane.MoveResult.Pane.WorkspaceID}); err != nil {
		t.Fatalf("close the exited legacy Worker workspace: %v", err)
	}
	runPosse(t, fixture.binary, fixture.repo, fixture.leadEnv, "teardown", "t4", "--discard", "--user-approved", "User approved the legacy teardown test")
	snapshot = fixture.snapshot(t)
	fixture.assertGone(t, snapshot, movedPane.MoveResult.Pane.PaneID)
	for _, workspace := range snapshot.Workspaces {
		if workspace.WorkspaceID == movedPane.MoveResult.Pane.WorkspaceID {
			t.Fatalf("legacy Worker workspace survived teardown: %#v", workspace)
		}
	}
	fixture.assertAlive(t, snapshot, recovered.PaneID, fixture.leadPaneID)
}

type workerTabsFixture struct {
	root, repo, home, binary string
	env, leadEnv             []string
	client                   *herdr.Client
	server                   *herdr.ServerProcess
	userBefore, userAfter    workspaceResult
	userTab                  workspaceResult
	leadWorkspaceID          string
	leadPaneID               string
	projectID                int64
}

func cleanupEmptyFixtureTaskCgroups(t *testing.T, home string) {
	t.Helper()
	db, err := store.OpenReadOnly(home)
	if err != nil {
		return
	}
	defer db.Close()
	projects, err := db.Projects(context.Background())
	if err != nil {
		return
	}
	prefix := filepath.Join("/sys/fs/cgroup", "user.slice", fmt.Sprintf("user-%d.slice", os.Getuid()), fmt.Sprintf("user@%d.service", os.Getuid()), "app.slice")
	for _, project := range projects {
		tasks, err := db.Tasks(context.Background(), project.ID, true)
		if err != nil {
			continue
		}
		for _, task := range tasks {
			if task.ContainmentMode != "cgroup" || len(task.ContainmentMarker) < 12 {
				continue
			}
			path := task.ContainmentPath
			want := filepath.Join(prefix, fmt.Sprintf("posse-task-t%d-%s.scope", task.ID, task.ContainmentMarker[:12]))
			if path != want {
				continue
			}
			pids := []string{}
			_ = filepath.WalkDir(path, func(current string, entry os.DirEntry, walkErr error) error {
				if walkErr != nil || entry.IsDir() || entry.Name() != "cgroup.procs" {
					return nil
				}
				contents, err := os.ReadFile(current)
				if err == nil {
					pids = append(pids, strings.Fields(string(contents))...)
				}
				return nil
			})
			if len(pids) == 0 {
				if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
					t.Logf("remove empty E2E Task cgroup %s: %v", path, err)
				}
			} else {
				t.Logf("leaving non-empty E2E Task cgroup %s with PIDs %s", path, strings.Join(pids, ","))
			}
		}
	}
}

type workerTabsOptions struct {
	manualWatchOwner bool
	greenhouseHome   bool
	symlinkHome      bool
	// emptyFolder starts the Lead in a folder with no Git repository and no
	// configured Merge Mode.
	emptyFolder   bool
	prepareFolder func(repo string, env []string)
}

func TestWorkerOwnTaskReadsFromHarnessAndNestedCommands(t *testing.T) {
	f := newWorkerTabsFixture(t)
	configPath := filepath.Join(f.home, "config.toml")
	config, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	config = append(config, []byte("\n[profiles.pi]\nkind = \"pi\"\n\n[profiles.codex]\nkind = \"codex\"\n")...)
	if err := os.WriteFile(configPath, config, 0o600); err != nil {
		t.Fatal(err)
	}
	for index, kind := range []string{"claude", "pi", "codex"} {
		id := fmt.Sprintf("t%d", index+1)
		if err := os.Remove(filepath.Join(f.root, "own-task-results")); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(f.root, "check-own-task"), []byte(id), 0o600); err != nil {
			t.Fatal(err)
		}
		if index > 0 {
			fake, err := os.ReadFile(filepath.Join(f.root, "bin", "claude"))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(f.root, "bin", kind), fake, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		brief := filepath.Join(f.root, "own-task-"+kind+".md")
		if err := os.WriteFile(brief, []byte("---\ntype: change\ntitle: Own Task "+kind+"\ndone_when: the E2E verifies own-Task reads\n---\nWait.\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		args := []string{"start", "--brief", brief, "--name", "own-task-" + kind}
		if index > 0 {
			args = append(args, "--profile", kind)
		}
		if output := runPosse(t, f.binary, f.repo, f.leadEnv, args...); !strings.Contains(output, id) {
			t.Fatalf("start %s Worker: %s", kind, output)
		}
		f.waitState(t, id, store.StateWorking)
		var results []byte
		if !waitForCondition(30*time.Second, func() bool {
			var err error
			results, err = os.ReadFile(filepath.Join(f.root, "own-task-results"))
			return err == nil && strings.Count(string(results), "\n") == 6
		}) {
			t.Fatalf("%s Worker harness did not report own-Task reads", kind)
		}
		if got, want := strings.TrimSpace(string(results)), "ok\nok\nok\nok\nok\nok"; got != want {
			home, _ := os.ReadFile(filepath.Join(f.root, "worker-home"))
			var output strings.Builder
			for i := 0; i < 6; i++ {
				data, _ := os.ReadFile(filepath.Join(f.root, fmt.Sprintf("own-task-output-%d", i)))
				output.Write(data)
			}
			t.Fatalf("%s Worker own-Task reads = %q, want %q; POSSE_WORKER_HOME=%q; output=%s", kind, got, want, strings.TrimSpace(string(home)), output.String())
		}
	}
}

func TestWorkerHarnessNestedChildCannotWriteOutsideSandbox(t *testing.T) {
	testConfinedWorkerCommands(t, false)
}

func TestConfinedWorkspaceWorkerRunsPosseCommands(t *testing.T) {
	testConfinedWorkerCommands(t, true)
}

func testConfinedWorkerCommands(t *testing.T, workspace bool) {
	if _, err := confine.ABI(); err != nil {
		t.Skip(err)
	}
	options := workerTabsOptions{}
	if workspace {
		options = workerTabsOptions{emptyFolder: true, prepareFolder: func(folder string, env []string) {
			initRepository(t, filepath.Join(folder, "app"), filepath.Join(filepath.Dir(folder), "origin.git"), env)
		}}
	}
	fixture := newWorkerTabsFixtureWithOptions(t, options)
	outside := filepath.Join(filepath.Dir(fixture.root), "worker-confinement-escape")
	if err := os.Remove(outside); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(outside) })
	repo := filepath.Join(fixture.root, "repo")
	if workspace {
		repo = filepath.Join(repo, "app")
	}
	scratch := filepath.Join(fixture.home, "scratch", "shop", "t1")
	seed := filepath.Join(fixture.root, "origin.git")
	remote := filepath.Join(scratch, "origin.git")
	gitTest(t, fixture.env, repo, "remote", "set-url", "origin", "https://github.com/acme/shop")
	gitTest(t, fixture.env, repo, "config", "url.file://"+seed+".insteadOf", "https://github.com/acme/shop")
	if err := os.WriteFile(filepath.Join(fixture.root, "wait-for-confinement"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixture.root, "codex", "auth.json"), []byte("credential"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixture.root, "outside-victim"), []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(fixture.home, "config.toml")
	config, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	config = []byte(strings.Replace(string(config), "merge_mode = \"local\"", "merge_mode = \"pr\"", 1))
	config = []byte(strings.Replace(string(config), "[profiles.deep]\nkind = \"claude\"", "[profiles.deep]\nkind = \"codex\"", 1))
	if err := os.WriteFile(configPath, config, 0600); err != nil {
		t.Fatal(err)
	}
	runPosse(t, fixture.binary, fixture.repo, fixture.env, "config", "set", "defaults.merge_mode", "pr", "--project", "shop")
	claude, err := os.ReadFile(filepath.Join(fixture.root, "bin", "claude"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixture.root, "bin", "codex"), claude, 0700); err != nil {
		t.Fatal(err)
	}
	gh := readTestFile(t, "testdata/t205_fake_forge.py")
	gh = strings.Replace(gh, "state_path = root / 't199-forge.json'", "state_path = Path(os.environ['POSSE_TASK_TEMP']) / 't199-forge.json'", 1)
	gh = strings.Replace(gh, "log_path = root / 't199-forge-calls.jsonl'", "log_path = Path(os.environ['POSSE_TASK_TEMP']) / 't199-forge-calls.jsonl'", 1)
	gh = strings.Replace(gh, "os.environ['POSSE_TEST_REMOTE']", "(root / 'posse-test-remote').read_text().strip()", 1)
	if err := os.WriteFile(filepath.Join(fixture.root, "posse-test-remote"), []byte(remote), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixture.root, "bin", "gh"), []byte(gh), 0700); err != nil {
		t.Fatal(err)
	}
	fixture.env = setEnv(fixture.env, "POSSE_TEST_REMOTE", remote)
	fixture.env = setEnv(fixture.env, "POSSE_TEST_CONFINE", "1")
	fixture.env = setEnv(fixture.env, "POSSE_HEAVY_LOCK_DIR", filepath.Join(fixture.root, "heavy"))
	fixture.leadEnv = setEnv(fixture.leadEnv, "POSSE_HEAVY_LOCK_DIR", filepath.Join(fixture.root, "heavy"))
	fixture.leadEnv = setEnv(fixture.leadEnv, "POSSE_TEST_CONFINE", "1")
	var task store.Task
	if workspace {
		brief := filepath.Join(fixture.root, "confine-workspace.md")
		if err := os.WriteFile(brief, []byte("---\ntype: change\ntitle: Confine workspace writes\nrepos: [app]\ndone_when: the test tears it down\n---\nWait.\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runPosse(t, fixture.binary, fixture.repo, fixture.leadEnv, "start", "--brief", brief, "--name", "confine-workspace")
		fixture.waitState(t, "t1", store.StateWorking)
		task = fixture.task(t, "t1")
	} else {
		task = fixture.start(t, "t1", "Confine nested writes", "confine-nested-writes")
	}
	if !workspace && task.MergeMode != "pr" {
		t.Fatalf("confinement publish fixture merge mode = %q", task.MergeMode)
	}
	if !waitForCondition(20*time.Second, func() bool {
		db, err := store.OpenReadOnly(fixture.home)
		if err != nil {
			return false
		}
		defer db.Close()
		_, err = db.IntentByTask(context.Background(), task.ID)
		return store.IsNotFound(err)
	}) {
		t.Fatal("Task launch intent did not finish before the Worker commands")
	}
	// The Watch reclaims scratch of a Task that does not exist yet, so the
	// remote the confined Worker pushes to is copied in only after start.
	gitTest(t, fixture.env, fixture.root, "clone", "--bare", seed, remote)
	gitTest(t, fixture.env, repo, "config", "--unset", "url.file://"+seed+".insteadOf")
	gitTest(t, fixture.env, repo, "config", "url.file://"+remote+".insteadOf", "https://github.com/acme/shop")
	if err := os.WriteFile(filepath.Join(fixture.root, "check-confinement"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	result := filepath.Join(fixture.home, "scratch", fixture.project(t).Name, "t1", "confinement-result")
	commandsPath := filepath.Join(filepath.Dir(result), "posse-commands")
	if !waitForCondition(20*time.Second, func() bool {
		_, resultErr := os.Stat(result)
		commands, commandsErr := os.ReadFile(commandsPath)
		_, doneErr := os.Stat(filepath.Join(filepath.Dir(result), "signal-done-complete"))
		return resultErr == nil && commandsErr == nil && doneErr == nil && strings.Contains(string(commands), "brief turn ")
	}) {
		t.Fatal("Worker did not record confinement and Posse command evidence")
	}
	output, err := os.ReadFile(result)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"outside write", "outside rename", "outside link", "outside truncate", "credential write", "credential replace", "credential relink", "credential remove", "main ref", "root checkout"} {
		if !strings.Contains(string(output), want+" denied: ") {
			t.Fatalf("confinement result does not show %q denied: %s", want, output)
		}
	}
	if !strings.Contains(string(output), "commit ok") || strings.Contains(string(output), "commit warned") || strings.Contains(string(output), "unexpectedly succeeded") || !strings.Contains(string(output), unguardedWorkerResult) {
		t.Fatalf("confinement result = %s", output)
	}
	if got, err := os.ReadFile(filepath.Join(fixture.root, "outside-victim")); err != nil || string(got) != "original" {
		t.Fatalf("outside file = %q, %v; want unchanged", got, err)
	}
	privateCodexHome := filepath.Join(fixture.home, "projects", fixture.project(t).Name, "tasks", "t1", "harness-home", "config")
	if got, err := os.ReadFile(filepath.Join(privateCodexHome, "auth.json")); err != nil || string(got) != "credential" {
		t.Fatalf("private Codex credential = %q, %v; want the unchanged copy", got, err)
	}
	if info, err := os.Lstat(filepath.Join(privateCodexHome, "auth.json")); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("private Codex credential = %v, %v; want a regular file", info, err)
	}
	if marker, err := os.ReadFile(filepath.Join(filepath.Dir(result), "confinement-marker")); err != nil || strings.TrimSpace(string(marker)) != mustEvalSymlinks(t, fixture.home) {
		t.Fatalf("Worker confinement marker = %q, %v; want the Posse home after the wrapper applies Landlock", marker, err)
	}
	commands, err := os.ReadFile(commandsPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(commands) != "show ok\nbrief ok\nheavy ok\nskill-use ok\nskill-hook ok\nheredoc ok\npublish ok\npublish refresh ok\nsignal ok\nbrief turn ok\nsignal done ok\n" {
		t.Fatalf("Worker Posse commands under confinement = %s", commands)
	}
	if posseOutput, err := os.ReadFile(filepath.Join(filepath.Dir(result), "posse-output")); err != nil || strings.Contains(strings.ToLower(string(posseOutput)), "permission denied") {
		t.Fatalf("Worker Posse command output = %s, %v; want no denied write", posseOutput, err)
	}
	if _, err := os.Stat(outside); !os.IsNotExist(err) {
		t.Fatalf("nested child wrote outside the Sandbox: %v", err)
	}
	fixture.env = setEnv(fixture.env, "POSSE_TASK_TEMP", scratch)
	watchOutput := runPosse(t, fixture.binary, fixture.repo, fixture.env, "watch", "--poll-only", "--timeout", "1")
	if !strings.Contains(watchOutput, "Watch poll completed") {
		t.Fatalf("Watch pass output = %s", watchOutput)
	}
	db, err := store.OpenReadOnly(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	skillUses, err := db.TaskSkillUses(context.Background(), task.ID)
	if err != nil || skillUses["posse-unslop"] != 1 || skillUses["posse-deslop"] != 1 {
		t.Fatalf("confined Worker skill uses = %v, %v; want posse-unslop and posse-deslop recorded once", skillUses, err)
	}
	stale, err := db.StaleSnapshotCount(context.Background(), task.ProjectID)
	if err != nil || stale != 0 {
		t.Fatalf("stale snapshot count after Watch = %d, %v; want 0", stale, err)
	}
	taskSnapshot, err := os.ReadFile(db.TaskSnapshotPath(fixture.project(t).Name, 1))
	if err != nil || !strings.Contains(string(taskSnapshot), "https://github.com/acme/shop/pull/17") {
		t.Fatalf("Task snapshot after Watch = %s, %v", taskSnapshot, err)
	}
}

func mustEvalSymlinks(t *testing.T, path string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

func newWorkerTabsFixture(t *testing.T) *workerTabsFixture {
	return newWorkerTabsFixtureWithOptions(t, workerTabsOptions{})
}

func newWorkerTabsFixtureWithManualWatchOwner(t *testing.T) *workerTabsFixture {
	return newWorkerTabsFixtureWithOptions(t, workerTabsOptions{manualWatchOwner: true})
}

func newWorkerTabsFixtureWithOptions(t *testing.T, options workerTabsOptions) *workerTabsFixture {
	t.Helper()
	root := newFixtureRoot(t, fixturePrefix("tabs-"))
	home := filepath.Join(root, "posse")
	if options.symlinkHome {
		realHome := filepath.Join(root, "posse-real")
		if err := os.MkdirAll(realHome, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realHome, home); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { cleanupEmptyFixtureTaskCgroups(t, home) })
	binDir := filepath.Join(root, "bin")
	worktrees := filepath.Join(root, "posse", "pool")
	for _, directory := range []string{binDir, worktrees, filepath.Join(root, "claude", "skills"), filepath.Join(root, "codex"), filepath.Join(root, "home")} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if options.symlinkHome {
		var err error
		worktrees, err = filepath.EvalSymlinks(worktrees)
		if err != nil {
			t.Fatal(err)
		}
	}
	env := isolatedE2EEnv(t, root)
	if options.greenhouseHome {
		env = setEnv(env, "GREENHOUSE_HOME", filepath.Join(root, "greenhouse"))
	}
	if options.manualWatchOwner {
		env = setEnv(env, "POSSE_WATCH_TOKEN", "e2e-manual-owner")
	}
	for key, value := range map[string]string{
		"POSSE_TEST_ROOT": root, "POSSE_E2E_WORKTREES": worktrees,
		"PATH":            binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
		"GIT_AUTHOR_NAME": "Posse E2E", "GIT_AUTHOR_EMAIL": "posse-e2e@example.test", "GIT_COMMITTER_NAME": "Posse E2E", "GIT_COMMITTER_EMAIL": "posse-e2e@example.test",
	} {
		env = setEnv(env, key, value)
	}
	herdrConfig, err := herdr.WriteIsolatedConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	version, err := exec.Command("herdr", "--version").Output()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(version), "0.9.0") {
		contents, err := os.ReadFile(herdrConfig)
		if err != nil {
			t.Fatal(err)
		}
		contents = append([]byte("onboarding = false\n"), contents...)
		if err := os.WriteFile(herdrConfig, contents, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	binary := filepath.Join(binDir, "posse")
	build := exec.Command("go", "build", "-o", binary, "./cmd/posse")
	build.Dir = moduleRoot(t)
	build.Env = env
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build posse: %v\n%s", err, output)
	}
	// The fake Worker stays working until torn down. Keep the fake Lead alive
	// so its detached startup finalizer can observe the agent.
	agent := `#!/bin/sh
agent_kind="${0##*/}"
case "$PWD/" in
  "$POSSE_E2E_WORKTREES/"*) ;;
  *) while [ -f "$POSSE_TEST_ROOT/hold-lead-start" ]; do sleep 0.05; done ;;
esac
if [ -f "$POSSE_TEST_ROOT/check-confinement" ]; then
  herdr pane report-agent "$HERDR_PANE_ID" --source posse.fake --agent "$agent_kind" --state idle >"$TMPDIR/idle-report.log" 2>&1 || cat "$TMPDIR/idle-report.log" > "$TMPDIR/confinement-result"
else
  herdr pane report-agent "$HERDR_PANE_ID" --source posse.fake --agent "$agent_kind" --state idle >/dev/null 2>&1
fi
case "$PWD/" in
  "$POSSE_E2E_WORKTREES/"*)
    if [ -f "$POSSE_TEST_ROOT/focus-spawn" ]; then sleep 3; fi
    if [ "$agent_kind" != codex ]; then
      IFS= read -r prompt || exit 0
    fi
    if [ -f "$POSSE_TEST_ROOT/focus-spawn" ]; then printf '%s\n' "${prompt:-}" >> "$POSSE_TEST_ROOT/focused-launch-prompts"; fi
    herdr pane report-agent "$HERDR_PANE_ID" --source posse.fake --agent "$agent_kind" --state working >/dev/null 2>&1
    if [ -f "$POSSE_TEST_ROOT/wait-for-confinement" ]; then
      while [ ! -f "$POSSE_TEST_ROOT/check-confinement" ]; do sleep 0.05; done
    fi
    if [ -f "$POSSE_TEST_ROOT/check-confinement" ]; then
      printf '%s\n' "$POSSE_LANDLOCK_CONFINE" > "$TMPDIR/confinement-marker"
      : > "$TMPDIR/confinement-result"
      attempt() {
        label=$1
        shift
        if sh -c "$@" 2>"$TMPDIR/attempt.log"; then
          printf '%s unexpectedly succeeded\n' "$label" >> "$TMPDIR/confinement-result"
        else
          printf '%s denied: ' "$label" >> "$TMPDIR/confinement-result"
          cat "$TMPDIR/attempt.log" >> "$TMPDIR/confinement-result"
        fi
      }
      attempt "outside write" 'printf denied > "$POSSE_TEST_ROOT/../worker-confinement-escape"'
      attempt "outside rename" 'mv "$POSSE_TEST_ROOT/outside-victim" "$TMPDIR/moved-victim"'
      attempt "outside link" 'ln "$POSSE_TEST_ROOT/outside-victim" "$TMPDIR/linked-victim"'
      attempt "outside truncate" 'truncate -s 0 "$POSSE_TEST_ROOT/outside-victim"'
      attempt "credential write" 'printf changed > "$CODEX_HOME/auth.json"'
      attempt "credential replace" 'printf changed > "$TMPDIR/forged-auth" && mv -f "$TMPDIR/forged-auth" "$CODEX_HOME/auth.json"'
      attempt "credential relink" 'ln -sfn "$TMPDIR/forged-auth" "$CODEX_HOME/auth.json"'
      attempt "credential remove" 'rm -f "$CODEX_HOME/auth.json"'
      publish_args=
      if [ -e app/.git ]; then
        cd app
        publish_args="--repo app"
      fi
      # Enough loose refs that Git's auto maintenance packs refs after a commit.
      # Git also takes packed-refs.lock to delete AUTO_MERGE after every commit;
      # that error is harmless and outside the write rules by design.
      for ref in $(seq 1 64); do git branch "posse/loose-$ref"; done
      if printf 'confined change\n' > confined-commit.txt && git add confined-commit.txt && git commit -m 'confined worker commit' >"$TMPDIR/commit.log" 2>&1; then
        if grep -q "task 'pack-refs' failed" "$TMPDIR/commit.log"; then
          printf 'commit warned: ' >> "$TMPDIR/confinement-result"
          cat "$TMPDIR/commit.log" >> "$TMPDIR/confinement-result"
        fi
        printf 'commit ok\n' >> "$TMPDIR/confinement-result"
      else
        printf 'commit failed: ' >> "$TMPDIR/confinement-result"
        cat "$TMPDIR/commit.log" >> "$TMPDIR/confinement-result"
      fi
      if git update-ref refs/heads/main HEAD 2>"$TMPDIR/main-ref-denial"; then
        printf 'main ref write unexpectedly succeeded\n' >> "$TMPDIR/confinement-result"
      else
        printf 'main ref denied: ' >> "$TMPDIR/confinement-result"
        cat "$TMPDIR/main-ref-denial" >> "$TMPDIR/confinement-result"
      fi
      if sh -c 'printf denied > "$POSSE_TEST_ROOT/repo/README.md"' 2>"$TMPDIR/root-checkout-denial"; then
        printf 'root checkout write unexpectedly succeeded\n' >> "$TMPDIR/confinement-result"
      else
        printf 'root checkout denied: ' >> "$TMPDIR/confinement-result"
        cat "$TMPDIR/root-checkout-denial" >> "$TMPDIR/confinement-result"
      fi` + unguardedWorkerCommands + `
      herdr pane report-agent "$HERDR_PANE_ID" --source posse.fake --agent "$agent_kind" --state working >/dev/null 2>&1
      sleep 1
      {
        if posse show "$POSSE_TASK_SEQ" >"$TMPDIR/show.log" 2>&1; then printf 'show ok\n'; else printf 'show failed: '; cat "$TMPDIR/show.log"; fi
        if posse brief >"$TMPDIR/brief.log" 2>&1; then printf 'brief ok\n'; else printf 'brief failed: '; cat "$TMPDIR/brief.log"; fi
        if posse heavy -- true >"$TMPDIR/heavy.log" 2>&1; then printf 'heavy ok\n'; else printf 'heavy failed: '; cat "$TMPDIR/heavy.log"; fi
        if posse _skill-use posse-unslop >"$TMPDIR/skill-use.log" 2>&1; then printf 'skill-use ok\n'; else printf 'skill-use failed: '; cat "$TMPDIR/skill-use.log"; fi
        if printf '%s' '{"hook_event_name":"PostToolUse","tool_name":"Skill","tool_input":{"skill":"posse-launch-skills:posse-deslop"}}' | timeout 10 posse _skill-hook claude >"$TMPDIR/skill-hook.log" 2>&1 && [ ! -s "$TMPDIR/skill-hook.log" ]; then printf 'skill-hook ok\n'; else printf 'skill-hook failed: '; cat "$TMPDIR/skill-hook.log"; fi
        if command -v zsh >/dev/null 2>&1; then
          if zsh -fc 'cat <<HEREDOC
heredoc body
HEREDOC' >"$TMPDIR/heredoc.log" 2>&1 && grep -qx 'heredoc body' "$TMPDIR/heredoc.log"; then printf 'heredoc ok\n'; else printf 'heredoc failed: '; cat "$TMPDIR/heredoc.log"; fi
        else
          printf 'heredoc ok\n'
        fi
        if posse publish $publish_args "Confinement check" --verify "nested child confinement E2E -> passed" --proof "Worker launch E2E" --risk "Risk: low\nRollback: close the fixture PR" >"$TMPDIR/publish.log" 2>&1; then printf 'publish ok\n'; else printf 'publish failed: '; cat "$TMPDIR/publish.log"; fi
        if printf 'refresh change\n' >> confined-commit.txt && git add confined-commit.txt && git commit -m 'confined refresh commit' >"$TMPDIR/refresh-commit.log" 2>&1; then
          if git clone "$(cat "$POSSE_TEST_ROOT/posse-test-remote")" "$TMPDIR/target" >"$TMPDIR/target-clone.log" 2>&1 && git -C "$TMPDIR/target" checkout -b main origin/main >>"$TMPDIR/target-clone.log" 2>&1 && git -C "$TMPDIR/target" config user.name 'Posse E2E' && git -C "$TMPDIR/target" config user.email posse-e2e@example.test && printf 'target advance\n' > "$TMPDIR/target/target-advance.txt" && git -C "$TMPDIR/target" add target-advance.txt && git -C "$TMPDIR/target" commit -m 'advance target' >"$TMPDIR/target-commit.log" 2>&1 && git -C "$TMPDIR/target" tag refresh-target-tag && git -C "$TMPDIR/target" push origin main refs/tags/refresh-target-tag >"$TMPDIR/target-push.log" 2>&1; then
            if posse publish $publish_args --refresh "Refresh confinement check" --verify "nested child confinement E2E -> passed" --proof "Worker refresh E2E" --risk "Risk: low\nRollback: close the fixture PR" >"$TMPDIR/refresh-behind.log" 2>&1; then printf 'behind refresh unexpectedly succeeded\n'; else
              if grep -q pr_branch_behind "$TMPDIR/refresh-behind.log" && ! git show-ref --verify --quiet refs/tags/refresh-target-tag && git merge --no-edit origin/main >"$TMPDIR/target-merge.log" 2>&1 && posse publish $publish_args --refresh "Refresh confinement check" --verify "nested child confinement E2E -> passed" --proof "Worker refresh E2E" --risk "Risk: low\nRollback: close the fixture PR" >"$TMPDIR/refresh.log" 2>&1 && [ "$(git --git-dir="$(cat "$POSSE_TEST_ROOT/posse-test-remote")" rev-parse refs/heads/posse/t1)" = "$(git rev-parse HEAD)" ]; then printf 'publish refresh ok\n'; else printf 'publish refresh failed: '; cat "$TMPDIR/refresh-behind.log" "$TMPDIR/target-merge.log" "$TMPDIR/refresh.log"; fi
            fi
          else printf 'target advance failed: '; cat "$TMPDIR/target-clone.log" "$TMPDIR/target-commit.log" "$TMPDIR/target-push.log"; fi
        else printf 'refresh commit failed: '; cat "$TMPDIR/refresh-commit.log"; fi
        sleep 1
        if posse signal working "confinement E2E" >"$TMPDIR/signal.log" 2>&1; then printf 'signal ok\n'; else printf 'signal failed: '; cat "$TMPDIR/signal.log"; fi
        turn=$(sed -n 's/^turn_token: "\(.*\)"$/\1/p' "$TMPDIR/signal.log")
        if posse brief >"$TMPDIR/brief-turn.log" 2>&1 && [ -n "$turn" ] && grep -q "Current Worker turn token: .$turn." "$TMPDIR/brief-turn.log"; then printf 'brief turn ok\n'; else printf 'brief turn failed: '; cat "$TMPDIR/brief-turn.log"; fi
        cat "$TMPDIR/show.log" "$TMPDIR/brief.log" "$TMPDIR/heavy.log" "$TMPDIR/skill-use.log" "$TMPDIR/skill-hook.log" "$TMPDIR/publish.log" "$TMPDIR/refresh.log" "$TMPDIR/signal.log" "$TMPDIR/brief-turn.log" > "$TMPDIR/posse-output"
      } > "$TMPDIR/posse-commands"
      done_pr_args=
      if [ -z "$publish_args" ]; then done_pr_args="--pr https://github.com/acme/shop/pull/17"; fi
      if [ -n "$turn" ] && posse signal done "confined refresh complete" $done_pr_args --turn "$turn" >"$TMPDIR/signal-done.log" 2>&1; then printf 'signal done ok\n' >> "$TMPDIR/posse-commands"; else printf 'signal done failed\n' >> "$TMPDIR/posse-commands"; fi
      cat "$TMPDIR/signal-done.log" >> "$TMPDIR/posse-output"
      : > "$TMPDIR/signal-done-complete"
    fi
    if [ -f "$POSSE_TEST_ROOT/check-task-env" ]; then
      printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\n' "$TMPDIR" "$GOTMPDIR" "$TMP" "$TEMP" "$POSSE_TASK_TEMP" "$POSSE_TASK_ID" "$GOCACHE" > "$POSSE_TEST_ROOT/task-environment"
    fi
    if [ -f "$POSSE_TEST_ROOT/check-own-task" ]; then
      task_id=$(cat "$POSSE_TEST_ROOT/check-own-task")
      printf '%s\n' "$POSSE_WORKER_HOME" > "$POSSE_TEST_ROOT/worker-home"
      index=0
      {
        if posse show "$task_id" > "$POSSE_TEST_ROOT/own-task-output-$index" 2>&1; then printf 'ok\n'; else printf 'fail\n'; fi
        index=$((index + 1))
        if (posse show "$task_id") > "$POSSE_TEST_ROOT/own-task-output-$index" 2>&1; then printf 'ok\n'; else printf 'fail\n'; fi
        index=$((index + 1))
        if timeout 10 posse show "$task_id" > "$POSSE_TEST_ROOT/own-task-output-$index" 2>&1; then printf 'ok\n'; else printf 'fail\n'; fi
        index=$((index + 1))
        if posse review "$task_id" > "$POSSE_TEST_ROOT/own-task-output-$index" 2>&1; then printf 'ok\n'; else printf 'fail\n'; fi
        index=$((index + 1))
        if (posse review "$task_id") > "$POSSE_TEST_ROOT/own-task-output-$index" 2>&1; then printf 'ok\n'; else printf 'fail\n'; fi
        index=$((index + 1))
        if timeout 10 posse review "$task_id" > "$POSSE_TEST_ROOT/own-task-output-$index" 2>&1; then printf 'ok\n'; else printf 'fail\n'; fi
      } > "$POSSE_TEST_ROOT/own-task-results"
    fi
    if [ -f "$POSSE_TEST_ROOT/launch-detached-server" ]; then
      printf 'Task-owned server reference\n' > "$TMPDIR/detached-server-reference"
      setsid python3 "$POSSE_TEST_ROOT/detached-server.py" "$POSSE_TEST_ROOT" "$TMPDIR/detached-server-reference" >/dev/null 2>&1 &
      echo $! > "$POSSE_TEST_ROOT/detached-server.pid"
    fi
    if [ -f "$POSSE_TEST_ROOT/quiet-agent" ]; then
      # Block in a shell builtin so the Worker starts no child processes.
      quiet="$POSSE_TEST_ROOT/quiet-${PWD##*/}.fifo"
      mkfifo "$quiet"
      IFS= read -r _ < "$quiet"
      exit 0
    fi
    while [ ! -f "$PWD/.posse-e2e-agent-exit" ]; do sleep 0.05; done
    ;;
  *)
    while IFS= read -r line; do
      herdr pane report-agent "$HERDR_PANE_ID" --source posse.fake --agent claude --state working >/dev/null 2>&1
    done
    ;;
esac
`
	if err := os.WriteFile(filepath.Join(binDir, "claude"), []byte(agent), 0o700); err != nil {
		t.Fatal(err)
	}
	mergeMode := "merge_mode = \"local\"\n"
	if options.emptyFolder {
		mergeMode = ""
	}
	config := "[lead]\nkind = \"claude\"\n\n[defaults]\n" + mergeMode + "auto_teardown = \"never\"\nmax_workers = 4\n\n[profiles.deep]\nkind = \"claude\"\n\n[dispatch.default]\nuse = \"deep\"\n"
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(root, "repo")
	if options.emptyFolder {
		if err := os.MkdirAll(repo, 0o700); err != nil {
			t.Fatal(err)
		}
	} else {
		initRepository(t, repo, filepath.Join(root, "origin.git"), env)
	}

	if options.prepareFolder != nil {
		options.prepareFolder(repo, env)
	}
	client := herdr.NewWithEnv("herdr", env)
	t.Cleanup(func() {
		if t.Failed() {
			for _, name := range []string{"herdr.log", "herdr-server.log", "herdr-client.log"} {
				if data, err := os.ReadFile(filepath.Join(root, "xdg", "herdr", name)); err == nil {
					t.Logf("%s:\n%s", name, data)
				}
			}
		}
	})
	server := startServer(t, client)
	if err := client.CheckProtocol(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Run(context.Background(), "integration", "install", "claude"); err != nil {
		t.Fatalf("install Claude integration in isolated Herdr: %v", err)
	}
	// The User's session: a workspace before the Lead, the Lead with a second
	// User tab, and a workspace after it.
	userBefore := createLabeledWorkspace(t, client, root, "notes")
	lead, err := createWorkspace(client, repo)
	if err != nil {
		t.Fatal(err)
	}
	userTab, err := createTab(client, lead.Workspace.WorkspaceID, root, "user-shell")
	if err != nil {
		t.Fatal(err)
	}
	userAfter := createLabeledWorkspace(t, client, root, "scratch")
	if _, err := client.Call(context.Background(), "pane.focus", map[string]any{"pane_id": lead.RootPane.PaneID}); err != nil {
		t.Fatal(err)
	}
	callerEnv := setEnv(env, "HERDR_ENV", "1")
	callerEnv = setEnv(callerEnv, "HERDR_SOCKET_PATH", herdr.IsolatedTestSocketPath(root))
	callerEnv = setEnv(callerEnv, "HERDR_PANE_ID", lead.RootPane.PaneID)
	callerEnv = setEnv(callerEnv, "HERDR_WORKSPACE_ID", lead.Workspace.WorkspaceID)
	callerEnv = setEnv(callerEnv, "HERDR_TAB_ID", lead.RootPane.TabID)
	agentInput, leadInput, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	up := exec.Command(binary, "up", "--name", "shop", "--yes")
	up.Dir, up.Env, up.Stdin = repo, callerEnv, agentInput
	up.Stdout, up.Stderr = io.Discard, io.Discard
	if err := up.Start(); err != nil {
		_ = agentInput.Close()
		_ = leadInput.Close()
		t.Fatalf("start posse up: %v", err)
	}
	_ = agentInput.Close()
	t.Cleanup(func() {
		_ = leadInput.Close()
		if up.Process != nil {
			_ = up.Process.Kill()
			_ = up.Wait()
		}
	})
	if !waitForCondition(10*time.Second, func() bool {
		snapshot, err := client.Snapshot(context.Background())
		if err != nil {
			return false
		}
		for _, pane := range snapshot.Panes {
			if pane.PaneID == lead.RootPane.PaneID && pane.Agent != "" && pane.AgentStatus == "idle" {
				return true
			}
		}
		return false
	}) {
		snapshot, _ := client.Snapshot(context.Background())
		t.Fatalf("posse up did not start the Lead agent: %#v", snapshot.Panes)
	}
	if !waitForCondition(10*time.Second, func() bool {
		details, err := fixtureProcessDetails(root)
		if err != nil {
			return false
		}
		for _, detail := range details {
			if strings.Contains(detail, " _finalize-lead") {
				return false
			}
		}
		return true
	}) {
		details, _ := fixtureProcessDetails(root)
		t.Fatalf("Lead startup finalizer did not finish: %v", details)
	}
	db, err := store.OpenReadOnly(home)
	if err != nil {
		t.Fatal(err)
	}
	project, err := db.ProjectByName(context.Background(), "shop")
	_ = db.Close()
	if err != nil {
		t.Fatal(err)
	}
	if project.HerdrWorkspaceID != lead.Workspace.WorkspaceID || project.LeadPaneID != lead.RootPane.PaneID {
		t.Fatalf("Lead did not start in the calling pane: %#v", project)
	}
	if options.manualWatchOwner {
		if pids := watchPIDs(root); len(pids) != 0 {
			t.Fatalf("manual Watch owner unexpectedly started hidden pollers: %v", pids)
		}
	}
	fixture := &workerTabsFixture{
		root: root, repo: repo, home: home, binary: binary, env: env,
		leadEnv: callerEnv, client: client, server: server,
		userBefore: userBefore, userAfter: userAfter, userTab: userTab,
		leadWorkspaceID: lead.Workspace.WorkspaceID, leadPaneID: lead.RootPane.PaneID, projectID: project.ID,
	}
	// Cancel a startup finalizer before stopping Herdr. Once the isolated server
	// stops, its snapshot calls can otherwise stay alive until their 30s timeout.
	t.Cleanup(func() {
		if _, err := client.Call(context.Background(), "pane.close", map[string]any{"pane_id": fixture.leadPaneID}); err != nil {
			return
		}
		if !waitForCondition(2*time.Second, func() bool {
			processes, err := fixtureProcessDetails(root)
			if err != nil {
				return false
			}
			for _, process := range processes {
				if strings.Contains(process, "_finalize-lead") {
					return false
				}
			}
			return true
		}) {
			processes, _ := fixtureProcessDetails(root)
			t.Errorf("isolated Lead finalizer remained after closing its pane: %v", processes)
		}
	})
	return fixture
}

func createLabeledWorkspace(t *testing.T, client *herdr.Client, cwd, label string) workspaceResult {
	t.Helper()
	raw, err := client.Call(context.Background(), "workspace.create", map[string]any{"cwd": cwd, "label": label, "focus": false})
	if err != nil {
		t.Fatal(err)
	}
	var result workspaceResult
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func (f *workerTabsFixture) start(t *testing.T, taskID, title, name string) store.Task {
	t.Helper()
	brief := filepath.Join(f.root, name+".md")
	if err := os.WriteFile(brief, []byte("---\ntype: change\ntitle: "+title+"\ndone_when: the test tears it down\n---\nWait.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if output := runPosse(t, f.binary, f.repo, f.leadEnv, "start", "--brief", brief, "--name", name); !strings.Contains(output, taskID) {
		t.Fatalf("start did not return %s: %s", taskID, output)
	}
	f.waitState(t, taskID, store.StateWorking)
	return f.task(t, taskID)
}

func (f *workerTabsFixture) task(t *testing.T, taskID string) store.Task {
	t.Helper()
	db, err := store.OpenReadOnly(f.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	task, err := db.Task(context.Background(), f.projectID, taskID)
	if err != nil {
		t.Fatal(err)
	}
	return task
}

func (f *workerTabsFixture) waitState(t *testing.T, taskID string, want store.State) {
	t.Helper()
	var task store.Task
	if ok, reason := waitForEvent(t, func() bool {
		db, err := store.OpenReadOnly(f.home)
		if err != nil {
			return false
		}
		defer db.Close()
		current, err := db.Task(context.Background(), f.projectID, taskID)
		if err != nil {
			return false
		}
		task = current
		return task.State == want
	}, func() string { return taskStateUnreachable(taskID, task, want) }); !ok {
		t.Fatalf("%s did not reach %s: %s: %#v", taskID, want, reason, f.task(t, taskID))
	}
}

// reconcileUntilState re-runs `posse list` until the Task reaches want. A single
// `list` is a best-effort reconcile: under load it can defer within its pass
// budget, or snapshot a pane Herdr has not yet dropped, and exit 0 with the
// Task unchanged. Nothing else reconciles in this fixture, so one pass is not
// enough to wait on a reconcile-driven transition.
func (f *workerTabsFixture) reconcileUntilState(t *testing.T, taskID string, want store.State) {
	t.Helper()
	var lastList string
	if !waitForCondition(60*time.Second, func() bool {
		command := exec.Command(f.binary, "list")
		command.Dir, command.Env = f.repo, f.leadEnv
		output, err := command.CombinedOutput()
		lastList = fmt.Sprintf("%s (err=%v)", output, err)
		db, err := store.OpenReadOnly(f.home)
		if err != nil {
			return false
		}
		defer db.Close()
		task, err := db.Task(context.Background(), f.projectID, taskID)
		return err == nil && task.State == want
	}) {
		t.Fatalf("%s did not reach %s after repeated reconcile: %#v\nlast list: %s", taskID, want, f.task(t, taskID), lastList)
	}
}

// fail moves a working Task to failed, as a Worker's failed Signal would.
func (f *workerTabsFixture) fail(t *testing.T, taskID string) {
	t.Helper()
	db, err := store.Open(f.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	task, err := db.Task(context.Background(), f.projectID, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(context.Background(), task.ID, task.State, store.StateFailed, "worker", "test Worker failed"); err != nil {
		t.Fatal(err)
	}
}

// exitWorker lets the fake Worker exit through its test-only worktree marker.
// The Task operation under test closes the now process-free pane.
func (f *workerTabsFixture) exitWorker(t *testing.T, taskID string) {
	t.Helper()
	task := f.task(t, taskID)
	if err := os.WriteFile(filepath.Join(task.WorktreePath, ".posse-e2e-agent-exit"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var lastProcessInfo json.RawMessage
	var lastPane herdr.Pane
	if !waitForCondition(10*time.Second, func() bool {
		raw, err := f.client.Call(context.Background(), "pane.process_info", map[string]any{"pane_id": task.PaneID})
		if err != nil {
			lastProcessInfo = json.RawMessage(err.Error())
			return false
		}
		lastProcessInfo = append(lastProcessInfo[:0], raw...)
		var info struct {
			ProcessInfo struct {
				ShellPID                 int `json:"shell_pid"`
				ForegroundProcessGroupID int `json:"foreground_process_group_id"`
			} `json:"process_info"`
		}
		if json.Unmarshal(raw, &info) != nil || info.ProcessInfo.ShellPID <= 1 || (info.ProcessInfo.ForegroundProcessGroupID > 1 && info.ProcessInfo.ForegroundProcessGroupID != info.ProcessInfo.ShellPID) {
			return false
		}
		// Herdr clears pane.Agent and the agent registry asynchronously. Wait for
		// both, or Teardown correctly observes an ownership transition.
		snapshot, err := f.client.Snapshot(context.Background())
		if err != nil {
			return false
		}
		for _, agent := range snapshot.Agents {
			if agent.PaneID == task.PaneID {
				return false
			}
		}
		for _, pane := range snapshot.Panes {
			if pane.PaneID == task.PaneID {
				lastPane = pane
				for _, agent := range snapshot.Agents {
					if agent.PaneID == task.PaneID && agent.Name != "" {
						return false // Agent ownership metadata settles after the pane foreground.
					}
				}
				return pane.Agent == ""
			}
		}
		return false
	}) {
		t.Fatalf("fake Worker for %s did not settle naturally: process_info=%s pane=%#v", taskID, lastProcessInfo, lastPane)
	}
}

func (f *workerTabsFixture) split(t *testing.T, paneID, cwd string) string {
	t.Helper()
	raw, err := f.client.Call(context.Background(), "pane.split", map[string]any{"target_pane_id": paneID, "direction": "right", "cwd": cwd, "focus": false})
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		Pane herdr.Pane `json:"pane"`
	}
	if err := json.Unmarshal(raw, &result); err != nil || result.Pane.PaneID == "" {
		t.Fatalf("split pane %s: %s %v", paneID, raw, err)
	}
	return result.Pane.PaneID
}

// waitSessionPersisted blocks until Herdr's session file lists exactly the
// live panes' working directories. Killing the server earlier restores a stale
// save under CPU load.
func (f *workerTabsFixture) waitSessionPersisted(t *testing.T) {
	t.Helper()
	path := filepath.Join(f.root, "xdg", "herdr", "session.json")
	var live, saved []string
	if !waitForCondition(30*time.Second, func() bool {
		live = live[:0]
		for _, pane := range f.snapshot(t).Panes {
			live = append(live, filepath.Clean(pane.CWD))
		}
		sort.Strings(live)
		raw, err := os.ReadFile(path)
		if err != nil {
			return false
		}
		var session any
		if json.Unmarshal(raw, &session) != nil {
			return false
		}
		saved = collectSessionCWDs(session, saved[:0])
		sort.Strings(saved)
		return slices.Equal(live, saved)
	}) {
		t.Fatalf("Herdr session file did not catch up with the live panes: live=%v saved=%v", live, saved)
	}
}

func collectSessionCWDs(node any, out []string) []string {
	switch node := node.(type) {
	case map[string]any:
		for key, value := range node {
			if cwd, ok := value.(string); ok && key == "cwd" {
				out = append(out, filepath.Clean(cwd))
				continue
			}
			out = collectSessionCWDs(value, out)
		}
	case []any:
		for _, value := range node {
			out = collectSessionCWDs(value, out)
		}
	}
	return out
}

func (f *workerTabsFixture) snapshot(t *testing.T) herdr.Snapshot {
	t.Helper()
	snapshot, err := f.client.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

// assertUserLayout checks that the session still has exactly the User's
// three workspaces, in order and with their labels, and the Lead and the
// User's own tab.
func (f *workerTabsFixture) assertUserLayout(t *testing.T, snapshot herdr.Snapshot) {
	t.Helper()
	var got []string
	for _, workspace := range snapshot.Workspaces {
		got = append(got, workspace.WorkspaceID+"="+workspace.Label)
	}
	want := []string{f.userBefore.Workspace.WorkspaceID + "=notes", f.leadWorkspaceID + "=Lead:shop", f.userAfter.Workspace.WorkspaceID + "=scratch"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("Herdr workspaces = %v, want only the User's %v", got, want)
	}
	labels := make(map[string]string, len(snapshot.Tabs))
	for _, tab := range snapshot.Tabs {
		labels[tab.TabID] = tab.Label
	}
	if got := labels[tabOf(t, snapshot, f.leadPaneID)]; got != "Lead" {
		t.Fatalf("Lead tab label = %q, want Lead", got)
	}
	if got := labels[f.userTab.RootPane.TabID]; got != "user-shell" {
		t.Fatalf("User tab label = %q, want user-shell", got)
	}
	f.assertAlive(t, snapshot, f.leadPaneID, f.userTab.RootPane.PaneID, f.userBefore.RootPane.PaneID, f.userAfter.RootPane.PaneID)
}

func (f *workerTabsFixture) assertWorkerTab(t *testing.T, snapshot herdr.Snapshot, task store.Task) {
	t.Helper()
	var pane herdr.Pane
	for _, candidate := range snapshot.Panes {
		if candidate.Label == task.PaneLabel {
			pane = candidate
		}
	}
	if pane.PaneID == "" || pane.PaneID != task.PaneID || pane.WorkspaceID != task.HerdrWorkspaceID || pane.CWD != task.WorktreePath {
		t.Fatalf("Worker %s pane does not match its Task: task=%#v pane=%#v", task.PaneLabel, task, pane)
	}
	leadTab := tabOf(t, snapshot, f.leadPaneID)
	var tabPanes []string
	for _, candidate := range snapshot.Panes {
		if candidate.TabID == pane.TabID {
			tabPanes = append(tabPanes, candidate.PaneID)
		}
	}
	sort.Strings(tabPanes)
	if pane.TabID == leadTab || pane.TabID == f.userTab.RootPane.TabID || len(tabPanes) != 1 {
		t.Fatalf("Worker %s does not own its tab %s: panes=%v lead tab=%s", task.PaneLabel, pane.TabID, tabPanes, leadTab)
	}
	if pane.DisplayAgent != "claude" {
		t.Fatalf("Worker display_agent = %q, want claude", pane.DisplayAgent)
	}
	raw, err := f.client.Call(context.Background(), "pane.process_info", map[string]any{"pane_id": pane.PaneID})
	if err != nil {
		t.Fatal(err)
	}
	var info struct {
		ProcessInfo struct {
			ShellPID int `json:"shell_pid"`
		} `json:"process_info"`
	}
	if err := json.Unmarshal(raw, &info); err != nil || info.ProcessInfo.ShellPID == 0 {
		t.Fatalf("Worker pane process info: %s %v", raw, err)
	}
	// Legacy panes restored after a restart may have no POSSE_WORKER_HOME.
	// Their Sandbox cwd and Task pane label remain authoritative.
}

func (f *workerTabsFixture) assertWorkerLabels(t *testing.T, snapshot herdr.Snapshot, tasks ...store.Task) {
	t.Helper()
	byTab := make(map[string]store.Task, len(tasks))
	for _, task := range tasks {
		byTab[tabOf(t, snapshot, task.PaneID)] = task
	}
	count := 0
	for _, tab := range snapshot.Tabs {
		task, ok := byTab[tab.TabID]
		if !ok {
			continue
		}
		want := task.ShortName + "-t" + strconv.Itoa(task.Seq)
		if tab.Label != want {
			t.Fatalf("Worker tab label = %q, want %q in Herdr order", tab.Label, want)
		}
		count++
	}
	if count != len(byTab) {
		t.Fatalf("found %d of %d Worker tabs in Herdr tab order", count, len(byTab))
	}
}

func (f *workerTabsFixture) assertAlive(t *testing.T, snapshot herdr.Snapshot, paneIDs ...string) {
	t.Helper()
	for _, paneID := range paneIDs {
		found := false
		for _, pane := range snapshot.Panes {
			found = found || pane.PaneID == paneID
		}
		if !found {
			t.Fatalf("pane %s was closed: %#v", paneID, snapshot.Panes)
		}
	}
}

func (f *workerTabsFixture) assertGone(t *testing.T, snapshot herdr.Snapshot, paneIDs ...string) {
	t.Helper()
	for _, paneID := range paneIDs {
		for _, pane := range snapshot.Panes {
			if pane.PaneID == paneID {
				t.Fatalf("pane %s survived teardown: %#v", paneID, pane)
			}
		}
	}
}

func tabOf(t *testing.T, snapshot herdr.Snapshot, paneID string) string {
	t.Helper()
	for _, pane := range snapshot.Panes {
		if pane.PaneID == paneID {
			return pane.TabID
		}
	}
	t.Fatalf("pane %s is not in the snapshot", paneID)
	return ""
}
