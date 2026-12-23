//go:build e2e

package e2e

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

func TestWorkspaceProjectWorkerUsesOrderedSubworkspaceAndTeardown(t *testing.T) {
	t.Parallel()
	f := newWorkerTabsFixture(t)
	repositoryWorker := f.start(t, "t1", "Repository worker", "repository-worker")
	workspaceRoot := filepath.Join(f.root, "stack")
	member := filepath.Join(workspaceRoot, "backend")
	if err := os.MkdirAll(member, 0o700); err != nil {
		t.Fatal(err)
	}
	greenhouse := filepath.Join(f.root, "bin", "greenhouse")
	if err := os.WriteFile(greenhouse, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	herdrBinary, err := exec.LookPath("herdr")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(herdrBinary, filepath.Join(f.root, "bin", "herdr")); err != nil {
		t.Fatal(err)
	}
	isolatedPath := filepath.Join(f.root, "bin") + string(os.PathListSeparator) + "/usr/bin:/bin"
	f.env = setEnv(f.env, "PATH", isolatedPath)
	f.leadEnv = setEnv(f.leadEnv, "PATH", isolatedPath)
	remote := filepath.Join(f.root, "backend-origin.git")
	initRepository(t, member, remote, f.env)
	gitTest(t, f.env, member, "remote", "set-url", "origin", "https://github.com/acme/backend.git")
	gitConfig := filepath.Join(f.root, "gitconfig")
	if err := os.WriteFile(gitConfig, []byte("[url \"file://"+remote+"\"]\n\tinsteadOf = https://github.com/acme/backend.git\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.env = setEnv(f.env, "GIT_CONFIG_GLOBAL", gitConfig)
	f.leadEnv = setEnv(f.leadEnv, "GIT_CONFIG_GLOBAL", gitConfig)
	db, err := store.Open(f.home)
	if err != nil {
		t.Fatal(err)
	}
	workspaceProject, err := db.CreateWorkspaceProject(context.Background(), "stack", workspaceRoot, []store.ProjectRepo{{Name: "backend", Path: "backend", DefaultBranch: "main", OriginHost: "github.com"}})
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for _, setting := range [][2]string{{"delivery", "greenhouse"}, {"max_workers", "1"}} {
		if output := runPosse(t, f.binary, workspaceRoot, f.leadEnv, "config", "set", setting[0], setting[1], "--project", "stack"); !strings.Contains(output, setting[1]) {
			t.Fatalf("configure %s: %s", setting[0], output)
		}
	}
	lead, err := createWorkspace(f.client, workspaceRoot)
	if err != nil {
		t.Fatal(err)
	}
	leadEnv := setEnv(f.env, "HERDR_ENV", "1")
	leadEnv = setEnv(leadEnv, "HERDR_SOCKET_PATH", herdr.IsolatedTestSocketPath(f.root))
	leadEnv = setEnv(leadEnv, "HERDR_PANE_ID", lead.RootPane.PaneID)
	leadEnv = setEnv(leadEnv, "HERDR_WORKSPACE_ID", lead.Workspace.WorkspaceID)
	leadEnv = setEnv(leadEnv, "HERDR_TAB_ID", lead.RootPane.TabID)
	runPosse(t, f.binary, workspaceRoot, leadEnv, "up", "--name", "stack", "--yes")
	if !waitForCondition(10*time.Second, func() bool {
		for _, pane := range f.snapshot(t).Panes {
			if pane.PaneID == lead.RootPane.PaneID && pane.Agent != "" {
				return true
			}
		}
		return false
	}) {
		t.Fatal("Workspace Project Lead did not start")
	}
	brief := filepath.Join(f.root, "workspace-worker.md")
	if err := os.WriteFile(brief, []byte("---\ntype: change\ntitle: fix(test): workspace worker\ndone_when: workspace worker opens in a sub-workspace\nrepos: [backend]\n---\nWait.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	output := runPosse(t, f.binary, workspaceRoot, leadEnv, "start", "--brief", brief, "--name", "workspace-worker")
	var task store.Task
	if !waitForCondition(20*time.Second, func() bool {
		db, err := store.OpenReadOnly(f.home)
		if err != nil {
			return false
		}
		defer db.Close()
		task, err = db.Task(context.Background(), workspaceProject.ID, "t1")
		return err == nil && legacyState(task) == stateWorking
	}) {
		t.Fatalf("Workspace Project Worker did not start: %s", output)
	}
	assertOrder := func() {
		t.Helper()
		snapshot := f.snapshot(t)
		ids := make([]string, len(snapshot.Workspaces))
		for i, workspace := range snapshot.Workspaces {
			ids[i] = workspace.WorkspaceID
		}
		for _, pair := range [][2]string{{f.leadWorkspaceID, repositoryWorker.HerdrWorkspaceID}, {lead.Workspace.WorkspaceID, task.HerdrWorkspaceID}} {
			index := -1
			for i, id := range ids {
				if id == pair[0] {
					index = i
					break
				}
			}
			if index < 0 || index+1 >= len(ids) || ids[index+1] != pair[1] {
				t.Fatalf("workspace order = %v, want Worker %s immediately after Lead %s", ids, pair[1], pair[0])
			}
		}
		workspaceFound := false
		workspaceLabelFound := false
		for _, workspace := range snapshot.Workspaces {
			if workspace.WorkspaceID == task.HerdrWorkspaceID {
				workspaceLabelFound = true
				if workspace.Label != "└ workspace-worker-t1" {
					t.Fatalf("Workspace Worker label = %q, want %q", workspace.Label, "└ workspace-worker-t1")
				}
			}
		}
		if !workspaceLabelFound {
			t.Fatalf("Workspace Worker workspace %s is missing", task.HerdrWorkspaceID)
		}
		for _, pane := range snapshot.Panes {
			if pane.WorkspaceID == task.HerdrWorkspaceID && pane.CWD == task.WorktreePath {
				workspaceFound = true
			}
		}
		if !workspaceFound {
			t.Fatalf("Workspace Worker is not anchored at its Sandbox root: %#v", snapshot.Workspaces)
		}
	}
	assertOrder()
	mirrorHook := filepath.Join(f.home, "mirrors", "stack", "backend.git", "hooks", "pre-push")
	if info, err := os.Stat(mirrorHook); !os.IsNotExist(err) && (err != nil || info.Mode().Perm()&0o111 != 0) {
		t.Fatalf("initial greenhouse Workspace start left an executable mirror hook: %v", err)
	}
	originalWorkspaceID := task.HerdrWorkspaceID
	refusalBrief := filepath.Join(f.root, "workspace-refusal.md")
	if err := os.WriteFile(refusalBrief, []byte("---\ntype: change\ntitle: fix(test): reject incompatible workspace delivery\ndone_when: incompatible workspace delivery is refused\ndelivery: greenhouse\nrepos: [backend]\n---\nWait.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, delivery := range []string{"pr", "local"} {
		if output := runPosse(t, f.binary, workspaceRoot, f.leadEnv, "config", "set", "repositories.backend.delivery", delivery, "--project", "stack"); !strings.Contains(output, delivery) {
			t.Fatalf("configure member for %s delivery: %s", delivery, output)
		}
		runPosseExpectingFailure(t, f, workspaceRoot, leadEnv, "member backend is configured for "+delivery+" delivery", "start", "--brief", refusalBrief, "--name", "workspace-"+delivery+"-refusal", "--queue")
	}
	for _, setting := range [][2]string{{"delivery", "local"}, {"repositories.backend.delivery", "greenhouse"}} {
		if output := runPosse(t, f.binary, workspaceRoot, f.leadEnv, "config", "set", setting[0], setting[1], "--project", "stack"); !strings.Contains(output, setting[1]) {
			t.Fatalf("configure %s: %s", setting[0], output)
		}
	}
	secondBrief := filepath.Join(f.root, "workspace-worker-second.md")
	if err := os.WriteFile(secondBrief, []byte("---\ntype: change\ntitle: fix(test): workspace worker second\ndone_when: workspace workers stay grouped\nrepos: [backend]\n---\nWait.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	output = runPosse(t, f.binary, workspaceRoot, leadEnv, "start", "--brief", secondBrief, "--name", "workspace-worker-second", "--queue")
	if !strings.Contains(output, "task: t2\n") || !strings.Contains(output, "state: queued\n") {
		t.Fatalf("queued Workspace Task output = %q, want task: t2 with state: queued", output)
	}
	queuedDB, err := store.OpenReadOnly(f.home)
	if err != nil {
		t.Fatal(err)
	}
	queued, err := queuedDB.Task(context.Background(), workspaceProject.ID, "t2")
	_ = queuedDB.Close()
	if err != nil || queued.State != store.StateQueued {
		t.Fatalf("second Workspace Task did not queue: %#v, %v", queued, err)
	}
	db, err = store.Open(f.home)
	if err != nil {
		t.Fatal(err)
	}
	if err := declareForTest(context.Background(), db, task.ID, "failed"); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(task.WorktreePath, ".posse-e2e-agent-exit"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	runPosse(t, f.binary, workspaceRoot, leadEnv, "status")
	var secondTask store.Task
	if !waitForCondition(20*time.Second, func() bool {
		db, err := store.OpenReadOnly(f.home)
		if err != nil {
			return false
		}
		defer db.Close()
		secondTask, err = db.Task(context.Background(), workspaceProject.ID, "t2")
		return err == nil && legacyState(secondTask) == stateWorking
	}) {
		t.Fatalf("queued Workspace Project Worker did not start: %s", output)
	}
	if info, err := os.Stat(mirrorHook); !os.IsNotExist(err) && (err != nil || info.Mode().Perm()&0o111 != 0) {
		t.Fatalf("queued greenhouse Workspace start left an executable mirror hook: %v", err)
	}
	assertGroupedOrder := func() {
		t.Helper()
		snapshot := f.snapshot(t)
		ids := make([]string, len(snapshot.Workspaces))
		for i, workspace := range snapshot.Workspaces {
			ids[i] = workspace.WorkspaceID
			if workspace.WorkspaceID == task.HerdrWorkspaceID && workspace.Label != "└ workspace-worker-t1" {
				t.Fatalf("first Workspace Worker label = %q", workspace.Label)
			}
			if workspace.WorkspaceID == secondTask.HerdrWorkspaceID && workspace.Label != "└ workspace-worker-second-t2" {
				t.Fatalf("second Workspace Worker label = %q", workspace.Label)
			}
		}
		leadIndex := -1
		for i, id := range ids {
			if id == lead.Workspace.WorkspaceID {
				leadIndex = i
				break
			}
		}
		if leadIndex < 0 || leadIndex+2 >= len(ids) || ids[leadIndex+1] != task.HerdrWorkspaceID || ids[leadIndex+2] != secondTask.HerdrWorkspaceID {
			t.Fatalf("Workspace Project sidebar order = %v, want Lead %s followed by %s, %s", ids, lead.Workspace.WorkspaceID, task.HerdrWorkspaceID, secondTask.HerdrWorkspaceID)
		}
	}
	assertGroupedOrder()
	db, err = store.Open(f.home)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if output := runPosse(t, f.binary, workspaceRoot, leadEnv, "config", "set", "max_workers", "2", "--project", "stack"); !strings.Contains(output, "2") {
		t.Fatalf("raise test Worker limit: %s", output)
	}
	runPosse(t, f.binary, workspaceRoot, leadEnv, "relaunch", "t1")
	if !waitForCondition(20*time.Second, func() bool {
		db, err := store.OpenReadOnly(f.home)
		if err != nil {
			return false
		}
		defer db.Close()
		current, err := db.Task(context.Background(), workspaceProject.ID, "t1")
		if err != nil || legacyState(current) != stateWorking {
			return false
		}
		task = current
		return task.HerdrWorkspaceID == originalWorkspaceID
	}) {
		t.Fatalf("Workspace Worker relaunch did not reuse sub-workspace %s", originalWorkspaceID)
	}
	assertOrder()
	assertGroupedOrder()
	if info, err := os.Stat(mirrorHook); !os.IsNotExist(err) && (err != nil || info.Mode().Perm()&0o111 != 0) {
		t.Fatalf("greenhouse Workspace relaunch left an executable mirror hook: %v", err)
	}
	if output := runPosse(t, f.binary, f.repo, f.leadEnv, "config", "set", "delivery", "pr", "--project", "shop"); !strings.Contains(output, "pr") {
		t.Fatalf("configure repository Project for PR delivery: %s", output)
	}
	gitTest(t, f.env, f.repo, "remote", "set-url", "origin", "https://github.com/acme/shop.git")
	repositoryBrief := filepath.Join(f.root, "repository-greenhouse.md")
	if err := os.WriteFile(repositoryBrief, []byte("---\ntype: change\ntitle: fix(test): repository greenhouse delivery\ndone_when: greenhouse Brief is rejected for a PR Project\ndelivery: greenhouse\n---\nWait.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runPosseExpectingFailure(t, f, f.repo, f.leadEnv, "is configured for pr delivery, whose push hook Greenhouse refuses", "start", "--brief", repositoryBrief, "--name", "repository-greenhouse")
	killServer(t, f.server)
	f.server = startServer(t, f.client)
	// The killed server saved no session, so the User opens the Project again.
	if lead, err = createWorkspace(f.client, workspaceRoot); err != nil {
		t.Fatal(err)
	}
	leadEnv = setEnv(leadEnv, "HERDR_PANE_ID", lead.RootPane.PaneID)
	leadEnv = setEnv(leadEnv, "HERDR_WORKSPACE_ID", lead.Workspace.WorkspaceID)
	leadEnv = setEnv(leadEnv, "HERDR_TAB_ID", lead.RootPane.TabID)
	runPosse(t, f.binary, workspaceRoot, leadEnv, "up")
	if !waitForCondition(30*time.Second, func() bool {
		db, err := store.OpenReadOnly(f.home)
		if err != nil {
			return false
		}
		defer db.Close()
		task, err = db.Task(context.Background(), workspaceProject.ID, "t1")
		if err != nil || legacyState(task) != stateWorking {
			return false
		}
		secondTask, err = db.Task(context.Background(), workspaceProject.ID, "t2")
		return err == nil && legacyState(secondTask) == stateWorking
	}) {
		t.Fatalf("Workspace Project Workers did not restore after Herdr restart: t1=%#v t2=%#v", task, secondTask)
	}
	projectDB, err := store.OpenReadOnly(f.home)
	if err != nil {
		t.Fatal(err)
	}
	workspaceProject, err = projectDB.ProjectByID(context.Background(), workspaceProject.ID)
	if closeErr := projectDB.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatal(err)
	}
	lead.Workspace.WorkspaceID = workspaceProject.HerdrWorkspaceID
	lead.RootPane.PaneID = workspaceProject.LeadPaneID
	leadEnv = setEnv(leadEnv, "HERDR_PANE_ID", workspaceProject.LeadPaneID)
	leadEnv = setEnv(leadEnv, "HERDR_WORKSPACE_ID", workspaceProject.HerdrWorkspaceID)
	assertGroupedOrder()
	db, err = store.Open(f.home)
	if err != nil {
		t.Fatal(err)
	}
	if err := declareForTest(context.Background(), db, task.ID, "done"); err != nil {
		t.Fatal(err)
	}
	if err := declareForTest(context.Background(), db, secondTask.ID, "failed"); err != nil {
		t.Fatal(err)
	}
	repos, err := db.TaskRepos(context.Background(), secondTask.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(context.Background(), `DELETE FROM task_members WHERE task_id=?`, secondTask.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	command := exec.Command(f.binary, "close", "t2")
	command.Dir, command.Env = workspaceRoot, leadEnv
	if output, err := command.CombinedOutput(); err == nil || !strings.Contains(string(output), "no members") {
		t.Fatalf("close accepted a Workspace Task with no listed members: err=%v output=%s", err, output)
	}
	db, err = store.Open(f.home)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.CreateTaskRepos(context.Background(), secondTask.ID, repos); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(context.Background(), `UPDATE task_members SET target_branch='' WHERE task_id=?`, secondTask.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	command = exec.Command(f.binary, "close", "t2")
	command.Dir, command.Env = workspaceRoot, leadEnv
	if output, err := command.CombinedOutput(); err == nil || !strings.Contains(string(output), "backend") {
		t.Fatalf("close accepted a Workspace member with no target: err=%v output=%s", err, output)
	}
	db, err = store.Open(f.home)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(context.Background(), `UPDATE task_members SET target_branch='main' WHERE task_id=?`, secondTask.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	rootWork := filepath.Join(secondTask.WorktreePath, "root-work.txt")
	if err := os.WriteFile(rootWork, []byte("root work\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if output, err := func() (string, error) {
		command := exec.Command(f.binary, "close", "t2")
		command.Dir, command.Env = workspaceRoot, leadEnv
		result, err := command.CombinedOutput()
		return string(result), err
	}(); err == nil || !strings.Contains(output, "root-work.txt") {
		t.Fatalf("close accepted workspace-root work: err=%v output=%s", err, output)
	}
	if _, err := os.Stat(rootWork); err != nil {
		t.Fatalf("refused close lost workspace-root work: %v", err)
	}
	if err := os.Remove(rootWork); err != nil {
		t.Fatal(err)
	}
	memberRoot := filepath.Join(workspaceRoot, "backend")
	gitTest(t, f.env, memberRoot, "fetch", "origin", "main")
	gitTest(t, f.env, memberRoot, "update-ref", "-d", "refs/heads/main")
	if ref := strings.TrimSpace(gitTest(t, f.env, memberRoot, "rev-parse", "--verify", "refs/remotes/origin/main")); ref == "" {
		t.Fatal("origin/main missing after removing local target")
	}
	if output := runPosse(t, f.binary, workspaceRoot, leadEnv, "close", "t2"); !strings.Contains(output, "state: torn-down") {
		t.Fatalf("empty Workspace Task did not close: %s", output)
	}
	if err := os.Remove(filepath.Join(task.WorktreePath, ".posse-e2e-agent-exit")); err != nil {
		t.Fatal(err)
	}
	memberWork := filepath.Join(task.WorktreePath, "backend", "unmerged.txt")
	if err := os.WriteFile(memberWork, []byte("unmerged\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	command = exec.Command(f.binary, "close", "t1")
	command.Dir, command.Env = workspaceRoot, leadEnv
	if output, err := command.CombinedOutput(); err == nil || !strings.Contains(string(output), "backend") {
		t.Fatalf("close accepted Workspace work in one member: err=%v output=%s", err, output)
	}
	if err := os.Remove(memberWork); err != nil {
		t.Fatal(err)
	}
	runPosse(t, f.binary, workspaceRoot, leadEnv, "close", "t1", "--discard", "--quote", "User approved the Workspace Project child teardown test")
	for _, workspace := range f.snapshot(t).Workspaces {
		if workspace.WorkspaceID == originalWorkspaceID {
			t.Fatalf("Workspace Project teardown left sub-workspace open: %#v", workspace)
		}
	}
	for _, pane := range f.snapshot(t).Panes {
		if pane.WorkspaceID == lead.Workspace.WorkspaceID && pane.PaneID == lead.RootPane.PaneID {
			return
		}
	}
	t.Fatal("Workspace Project teardown closed its Lead")
}
