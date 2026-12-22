package app

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func mustExec(t *testing.T, db *store.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(context.Background(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func (adapter *changingSnapshotAdapter) Call(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
	raw, err := adapter.Fake.Call(ctx, method, params)
	if err != nil {
		return raw, err
	}
	if method == "pane.process_info" {
		var response struct {
			ProcessInfo struct {
				PaneID string `json:"pane_id"`
			} `json:"process_info"`
		}
		if json.Unmarshal(raw, &response) == nil && response.ProcessInfo.PaneID != "" {
			return raw, nil
		}
		paneID, _ := params["pane_id"].(string)
		adapter.mu.Lock()
		var pane herdr.Pane
		found := false
		for _, candidate := range adapter.snapshot.Panes {
			if candidate.PaneID == paneID {
				pane, found = candidate, true
				break
			}
		}
		adapter.mu.Unlock()
		if !found {
			return raw, nil
		}
		shellPID := 1 << 30 // Above the kernel's highest PID, so a stop path signals nothing.
		foreground, foregroundProcesses := shellPID, []map[string]any(nil)
		if pane.Agent != "" {
			foreground = os.Getpid()
			cwd := pane.CWD
			if cwd == "" {
				cwd = "/"
			}
			foregroundProcesses = []map[string]any{{"pid": foreground, "name": pane.Agent, "cwd": cwd}}
		}
		return json.Marshal(map[string]any{"process_info": map[string]any{
			"pane_id": paneID, "shell_pid": shellPID, "foreground_process_group_id": foreground,
			"foreground_processes": foregroundProcesses,
		}})
	}
	adapter.mu.Lock()
	defer adapter.mu.Unlock()
	switch method {
	case "pane.close":
		if adapter.afterClose != nil {
			adapter.afterClose()
		}
		paneID, _ := params["pane_id"].(string)
		kept := adapter.snapshot.Panes[:0]
		for _, pane := range adapter.snapshot.Panes {
			if pane.PaneID != paneID {
				kept = append(kept, pane)
			}
		}
		adapter.snapshot.Panes = kept
	case "tab.close":
		tabID, _ := params["tab_id"].(string)
		kept := adapter.snapshot.Panes[:0]
		for _, pane := range adapter.snapshot.Panes {
			if pane.TabID != tabID {
				kept = append(kept, pane)
			}
		}
		adapter.snapshot.Panes = kept
	case "workspace.close":
		workspaceID, _ := params["workspace_id"].(string)
		kept := adapter.snapshot.Panes[:0]
		for _, pane := range adapter.snapshot.Panes {
			if pane.WorkspaceID != workspaceID {
				kept = append(kept, pane)
			}
		}
		adapter.snapshot.Panes = kept
	}
	return raw, nil
}

func (adapter *changingSnapshotAdapter) Snapshot(ctx context.Context) (herdr.Snapshot, error) {
	adapter.mu.Lock()
	defer adapter.mu.Unlock()
	adapter.snapshotsSeen++
	shouldClose := adapter.autoCloseAfterSnapshot > 0 && adapter.snapshotsSeen >= adapter.autoCloseAfterSnapshot
	if adapter.autoCloseWhenFile != "" && adapter.autoClosePaneID != "" {
		if _, err := os.Stat(adapter.autoCloseWhenFile); err == nil {
			shouldClose = true
		}
	}
	if shouldClose && adapter.autoClosePaneID != "" {
		panes := adapter.snapshot.Panes[:0]
		for _, pane := range adapter.snapshot.Panes {
			if pane.PaneID != adapter.autoClosePaneID {
				panes = append(panes, pane)
			}
		}
		adapter.snapshot.Panes = panes
	}
	return adapter.snapshot, nil
}

func (adapter *changingSnapshotAdapter) currentSnapshot() herdr.Snapshot {
	adapter.mu.Lock()
	defer adapter.mu.Unlock()
	return adapter.snapshot
}

func (f startFixture) onlyTask(t *testing.T) (store.Task, []store.Notice) {
	t.Helper()
	db := openStore(t, f.home)
	tasks, err := db.Tasks(context.Background(), f.project.ID, true)
	if err != nil || len(tasks) != 1 {
		t.Fatalf("Tasks = %#v, %v", tasks, err)
	}
	notices, err := db.Notices(context.Background(), f.project.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	return tasks[0], notices
}

func (f startFixture) start(t *testing.T) (int, string) {
	t.Helper()
	output := &bytes.Buffer{}
	cli := f.service.CLI()
	cli.Out, cli.ErrOut = output, output
	code := cli.Run([]string{"start", "--brief", f.brief, "--name", "launch-probe"})
	return code, output.String()
}

func (h *upHarness) db(t *testing.T) *store.DB {
	t.Helper()
	return openStore(t, h.home)
}

func (h *upHarness) run(args ...string) int {
	h.out.Reset()
	cli := h.service.CLI()
	cli.Out, cli.ErrOut = &h.out, &h.out
	return cli.Run(args)
}

func assertLeadMetadataCall(t *testing.T, fake *herdr.Fake, paneID, harness string) {
	t.Helper()
	for _, call := range fake.Calls {
		if call.Method != "pane.report_metadata" || call.Params["pane_id"] != paneID || call.Params["title"] != "Lead: shop" {
			continue
		}
		if call.Params["display_agent"] == harness && call.Params["tokens"] == nil {
			return
		}
	}
	t.Fatalf("Lead metadata did not preserve its role and show harness %q: %#v", harness, fake.Calls)
}

func countNoticeKind(notices []store.Notice, kind string) int {
	count := 0
	for _, notice := range notices {
		if notice.Kind == kind {
			count++
		}
	}
	return count
}

func equalStrings(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

func fastLaunchRetries(t *testing.T) {
	t.Helper()
	promptDelay, startDelay, startWait, readyWait := launchPromptRetryDelay, agentStartRetryDelay, agentStartBusyWait, agentReadyWait
	launchPromptRetryDelay, agentStartRetryDelay, agentStartBusyWait, agentReadyWait = 0, 0, 50*time.Millisecond, 600*time.Millisecond
	t.Cleanup(func() {
		launchPromptRetryDelay, agentStartRetryDelay, agentStartBusyWait, agentReadyWait = promptDelay, startDelay, startWait, readyWait
	})
}

func markPRFixtureWorkerExited(fake *herdr.Fake) {
	fake.SnapshotValue.Agents = nil
	for index := range fake.SnapshotValue.Panes {
		if fake.SnapshotValue.Panes[index].PaneID == "w2:p1" {
			fake.SnapshotValue.Panes[index].Agent = ""
			fake.SnapshotValue.Panes[index].AgentStatus = ""
		}
	}
	fake.Results["pane.process_info"] = []byte(`{"process_info":{"pane_id":"w2:p1","shell_pid":1073741824,"foreground_process_group_id":1073741824,"foreground_processes":[]}}`)
}

func newFirstOutcomeFixture(t *testing.T) firstOutcomeFixture {
	t.Helper()
	root := t.TempDir()
	home, repo := filepath.Join(root, "posse"), filepath.Join(root, "repo")
	initRepo(t, repo)
	setupFollowupAgentPath(t, "pi")
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "xdg"))
	t.Setenv("POSSE_HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(root, "claude"))
	t.Setenv("CODEX_HOME", filepath.Join(root, "codex"))
	t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(root, "pi"))
	if err := os.MkdirAll(filepath.Join(root, "pi"), 0o700); err != nil {
		t.Fatal(err)
	}
	db := openStore(t, home)
	project, err := db.CreateProject(context.Background(), "shop", repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetProjectLead(context.Background(), project.ID, "w1", "w1:p1", "posse:shop:lead"); err != nil {
		t.Fatal(err)
	}
	project, err = db.ProjectByID(context.Background(), project.ID)
	if err != nil {
		t.Fatal(err)
	}
	fake := herdr.NewFake()
	fake.SnapshotValue = herdr.Snapshot{
		Workspaces: []herdr.Workspace{{WorkspaceID: "w1", Label: "Lead:shop"}},
		Panes:      []herdr.Pane{{PaneID: "w1:p1", WorkspaceID: "w1", Label: project.LeadLabel, Agent: "pi", AgentStatus: "idle", Focused: true}},
		Agents:     []herdr.Agent{{PaneID: "w1:p1", Kind: "pi"}},
	}
	fake.Results["server.agent_manifests"] = json.RawMessage(`{"agents":[{"kind":"pi","available":true}]}`)
	fake.Results["agent.get"] = json.RawMessage(`{"agent":{"agent_status":"idle","interactive_ready":true,"launch_pending":false}}`)
	fake.RunOut["plugin list --json"] = []byte(`{"plugins":[]}`)
	fake.RunOut["integration status"] = []byte("pi: installed\n")
	fake.RunOut["plugin log list --plugin posse.herdr"] = []byte(`{}`)
	brief := filepath.Join(root, "brief.md")
	if err := os.WriteFile(brief, []byte("---\ntype: change\ntitle: fix(test): first outcome\ndone_when: verified\n---\nMake a change.\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(repo)
	return firstOutcomeFixture{root: root, home: home, repo: repo, brief: brief, service: testService(home, fake), fake: fake, db: db, project: project}
}

func newMergedLocalTeardownFixture(t *testing.T) (*prMergeFixture, store.Task, config.Config) {
	t.Helper()
	fixture := newPRMergeFixture(t, "local", stateDone)
	t.Cleanup(func() { _ = fixture.db.Close() })
	if err := os.WriteFile(filepath.Join(fixture.home, "config.toml"), []byte(`delivery = "local"
[defaults]
auto_teardown = "finished"
`), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, fixture.repo, "merge", "--ff-only", "refs/heads/posse/t1")
	ctx := context.Background()
	if err := declareForTest(ctx, fixture.db, fixture.task.ID, "merging"); err != nil {
		t.Fatal(err)
	}
	if err := declareForTest(ctx, fixture.db, fixture.task.ID, "merged"); err != nil {
		t.Fatal(err)
	}
	task, err := fixture.db.TaskByID(ctx, fixture.project.ID, fixture.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(fixture.home, fixture.project.Name)
	if err != nil {
		t.Fatal(err)
	}
	return fixture, task, cfg
}

func newStartFixture(t *testing.T) startFixture {
	t.Helper()
	fastLaunchRetries(t)
	ctx := context.Background()
	repo, home := newTestRepo(t)
	root := filepath.Dir(home)
	if err := os.MkdirAll(filepath.Join(home, "projects", "shop"), 0o700); err != nil {
		t.Fatal(err)
	}
	globalConfig := "delivery = \"local\"\n\n[profiles.claude]\nharness = \"claude\"\n\n[dispatch]\ndefault = \"claude\"\n"
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(globalConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	briefPath := filepath.Join(root, "brief.md")
	if err := os.WriteFile(briefPath, []byte("---\ntype: change\ntitle: fix(test): launch probe\ndone_when: the Worker acts\n---\nCreate a committed file.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	db := openStore(t, home)
	project, err := db.CreateProject(ctx, "shop", repo, "main")
	if err == nil {
		err = db.SetProjectLead(ctx, project.ID, "w1", "w1:p1", "posse:shop:lead")
	}
	if closeErr := db.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatal(err)
	}
	fake := herdr.NewFake()
	fake.SnapshotValue = herdr.Snapshot{Panes: []herdr.Pane{{PaneID: "w1:p1", WorkspaceID: "w1", Label: "posse:shop:lead", Agent: "claude", AgentStatus: "idle"}}}
	fake.Results["tab.create"] = json.RawMessage(`{"tab":{"tab_id":"w1:t2","workspace_id":"w1"},"root_pane":{"pane_id":"w1:p2","tab_id":"w1:t2"}}`)
	fake.Results["agent.get"] = json.RawMessage(`{"agent":{"agent_status":"idle","interactive_ready":true,"launch_pending":false}}`)
	installTestHarness(t, root, "claude")
	t.Chdir(repo)
	return startFixture{fake: fake, service: testService(home, fake), home: home, repo: repo, brief: briefPath, project: project}
}

func newUpHarness(t *testing.T, root, cwd string) *upHarness {
	t.Helper()
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	t.Setenv("HERDR_WORKSPACE_ID", "w1")
	t.Chdir(cwd)
	harness := &upHarness{fake: herdr.NewFake(), home: filepath.Join(root, "posse")}
	harness.fake.SnapshotValue = herdr.Snapshot{Panes: []herdr.Pane{{PaneID: "w1:p1", WorkspaceID: "w1", Focused: true}}}
	harness.service = testService(harness.home, harness.fake)
	return harness
}

// setUpLead runs the Lead setup as the agent `posse up` opened, then ends that agent.
func (harness *upHarness) setUpLead(t *testing.T) int {
	t.Helper()
	for key, value := range harness.service.pendingLead.Env {
		t.Setenv(key, value)
	}
	pane := &harness.fake.SnapshotValue.Panes[0]
	pane.Agent, pane.AgentStatus = "claude", "idle"
	code := harness.run("up", "--instructions")
	pane.Agent, pane.AgentStatus = "", ""
	t.Setenv(leadSetupEnv, "")
	return code
}

func outcomeCLI(t *testing.T, service *Service, wantCode int, args ...string) string {
	t.Helper()
	code, output := runCLI(t, service, args...)
	if code != wantCode {
		t.Fatalf("%v exit=%d want=%d:\n%s", args, code, wantCode, output)
	}
	return output
}

func paneBusy() error {
	return &herdr.Error{Code: "agent_pane_busy", Message: "agent target pane w1:p1 is not an available shell"}
}

func updateBareMain(t *testing.T, fixture *prMergeFixture, filename, contents string) string {
	t.Helper()
	checkout := filepath.Join(fixture.root, "upstream-change")
	gitTest(t, fixture.root, "clone", "--branch", "main", fixture.remote, checkout)
	gitTest(t, checkout, "config", "user.name", "Posse test")
	gitTest(t, checkout, "config", "user.email", "posse-test@example.test")
	if err := os.WriteFile(filepath.Join(checkout, filename), []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, checkout, "add", filename)
	gitTest(t, checkout, "commit", "-m", "upstream change")
	gitTest(t, checkout, "push", "origin", "main")
	return strings.TrimSpace(gitTest(t, checkout, "rev-parse", "HEAD"))
}

func workspaceFixture(t *testing.T, root string) string {
	t.Helper()
	workspace := filepath.Join(root, "stack")
	for _, name := range []string{"backend", "worker", "e2e-tool"} {
		initRepo(t, filepath.Join(workspace, name))
	}
	for _, name := range []string{"backend", "worker"} {
		remote := filepath.Join(root, "remotes", name+".git")
		if err := os.MkdirAll(remote, 0o700); err != nil {
			t.Fatal(err)
		}
		gitTest(t, remote, "init", "--bare", "-b", "main")
		gitTest(t, filepath.Join(workspace, name), "remote", "add", "origin", remote)
		gitTest(t, filepath.Join(workspace, name), "push", "-u", "origin", "main")
		gitTest(t, filepath.Join(workspace, name), "remote", "set-head", "origin", "main")
	}
	if err := os.MkdirAll(filepath.Join(workspace, ".worktrees"), 0o700); err != nil {
		t.Fatal(err)
	}
	gitTest(t, filepath.Join(workspace, "backend"), "worktree", "add", "-b", "side", filepath.Join(workspace, "backend-side"))
	initRepo(t, filepath.Join(workspace, ".hidden"))
	if err := os.MkdirAll(filepath.Join(workspace, "docs"), 0o700); err != nil {
		t.Fatal(err)
	}
	for path, contents := range map[string]string{"CLAUDE.md": "how the repos fit together\n", "docs/arch.md": "arch\n", ".env": "TOKEN=1\n"} {
		if err := os.WriteFile(filepath.Join(workspace, path), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	resolved, err := filepath.EvalSymlinks(workspace)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

type changingSnapshotAdapter struct {
	*herdr.Fake
	mu                     sync.Mutex
	snapshot               herdr.Snapshot
	afterClose             func()
	autoCloseWhenFile      string
	autoClosePaneID        string
	autoCloseAfterSnapshot int
	snapshotsSeen          int
}

type firstOutcomeFixture struct {
	root, home, repo, brief string
	service                 *Service
	fake                    *herdr.Fake
	db                      *store.DB
	project                 store.Project
}

type startFixture struct {
	fake    *herdr.Fake
	service *Service
	home    string
	repo    string
	brief   string
	project store.Project
}

type upHarness struct {
	service *Service
	fake    *herdr.Fake
	home    string
	out     bytes.Buffer
}
