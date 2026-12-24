//go:build e2e

package e2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

func claudeLocalModel(t *testing.T, respond func(int, string) []map[string]any) *httptest.Server {
	t.Helper()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !strings.HasPrefix(r.URL.Path, "/v1/messages") {
			_, _ = io.WriteString(w, `{}`)
			return
		}
		blocks := respond(int(calls.Add(1)), string(body))
		w.Header().Set("Content-Type", "text/event-stream")
		event := func(name string, data any) {
			encoded, _ := json.Marshal(data)
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, encoded)
		}
		event("message_start", map[string]any{"type": "message_start", "message": map[string]any{"id": "msg_local", "type": "message", "role": "assistant", "model": "claude-sonnet-4-6", "content": []any{}, "stop_reason": nil, "usage": map[string]int{"input_tokens": 1, "output_tokens": 1}}})
		reason := "end_turn"
		for index, block := range blocks {
			start := map[string]any{"type": block["type"]}
			delta := map[string]any{"type": "text_delta", "text": block["text"]}
			if block["type"] == "tool_use" {
				reason = "tool_use"
				start["id"], start["name"], start["input"] = block["id"], block["name"], map[string]any{}
				encoded, _ := json.Marshal(block["input"])
				delta = map[string]any{"type": "input_json_delta", "partial_json": string(encoded)}
			} else {
				start["text"] = ""
			}
			event("content_block_start", map[string]any{"type": "content_block_start", "index": index, "content_block": start})
			event("content_block_delta", map[string]any{"type": "content_block_delta", "index": index, "delta": delta})
			event("content_block_stop", map[string]any{"type": "content_block_stop", "index": index})
		}
		event("message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": reason, "stop_sequence": nil}, "usage": map[string]int{"output_tokens": 1}})
		event("message_stop", map[string]any{"type": "message_stop"})
	}))
	t.Cleanup(server.Close)
	return server
}

func showAfterActiveTeardown(t *testing.T, f *prLifecycleFixture, taskID string) string {
	t.Helper()
	command := exec.Command(f.binary, "status", taskID)
	command.Dir, command.Env = f.repo, f.leadEnv
	output, err := command.CombinedOutput()
	result, err := finishShowAfterTeardown(t, f, taskID, output, err)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

type stressWorker struct {
	taskID int64
	seq    int
	cwd    string
	env    []string
}

func createStressWorkers(t *testing.T, f *prLifecycleFixture, workerCount int, branchFor func(int) string) []stressWorker {
	t.Helper()
	client := &herdr.Client{Binary: "herdr", Env: append([]string(nil), f.env...)}
	ctx := context.Background()
	workers := make([]stressWorker, 0, workerCount)
	for seq := 1; seq <= workerCount; seq++ {
		label := fmt.Sprintf("posse:shop:t%d", seq)
		worker, err := createTab(client, f.project.HerdrWorkspaceID, f.repo, label)
		if err != nil {
			t.Fatalf("create isolated Worker %d pane: %v", seq, err)
		}
		if _, err := client.Call(ctx, "pane.rename", map[string]any{"pane_id": worker.RootPane.PaneID, "label": label}); err != nil {
			t.Fatalf("label isolated Worker %d pane: %v", seq, err)
		}
		branch := branchFor(seq)
		taskID, err := f.db.CreateTask(ctx, f.project.ID, store.Task{
			Seq: seq, Type: "change", Title: fmt.Sprintf("Concurrent store stress %d", seq), ShortName: fmt.Sprintf("concurrent-store-stress-%d", seq),
			Profile: "deep", MergeMode: "local", Branch: branch, BaseRef: "main",
			HerdrWorkspaceID: f.project.HerdrWorkspaceID, PaneID: worker.RootPane.PaneID,
			PaneLabel: label, AgentName: "claude", AutonomyMerge: "ask",
		})
		if err != nil {
			t.Fatalf("create isolated Worker %d Task: %v", seq, err)
		}
		path := filepath.Join(f.root, "posse", "pool", fmt.Sprintf("t%d", seq))
		if err := f.db.SetTaskWorktree(ctx, taskID, path); err != nil {

			t.Fatalf("acquire isolated Worker %d Sandbox: %v", seq, err)
		}
		gitTest(t, f.env, f.repo, "worktree", "add", "-b", branch, path, "main")
		if err := declareForTest(ctx, f.db, taskID, "working"); err != nil {
			t.Fatalf("start isolated Worker %d Task: %v", seq, err)
		}
		workerEnv := setEnv(f.env, "HERDR_ENV", "1")
		workerEnv = setEnv(workerEnv, "HERDR_PANE_ID", worker.RootPane.PaneID)
		workerEnv = setEnv(workerEnv, "HERDR_WORKSPACE_ID", f.project.HerdrWorkspaceID)
		workerEnv = setEnv(workerEnv, "HERDR_TAB_ID", worker.RootPane.TabID)
		if _, err := client.Run(ctx, "pane", "run", worker.RootPane.PaneID, "exec bash -c 'exec -a claude sleep 3600'"); err != nil {
			t.Fatalf("start isolated Worker %d process: %v", seq, err)
		}
		if _, err := client.Run(ctx, "pane", "report-agent", worker.RootPane.PaneID, "--source", "posse.fake", "--agent", "claude", "--state", "working"); err != nil {
			t.Fatalf("mark isolated Worker %d working: %v", seq, err)
		}
		workers = append(workers, stressWorker{taskID: taskID, seq: seq, cwd: path, env: workerEnv})
	}
	return workers
}

func runStressCommand(binary, cwd string, env []string, args []string) stressCommandResult {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, binary, args...)
	command.Dir, command.Env = cwd, env
	output, err := command.CombinedOutput()
	result := stressCommandResult{args: args, output: string(output), err: err}
	if command.ProcessState != nil {
		result.cpu = command.ProcessState.UserTime() + command.ProcessState.SystemTime()
	}
	return result
}

type stressCommandResult struct {
	args   []string
	output string
	err    error
	cpu    time.Duration
}

func finishShowAfterTeardown(t *testing.T, f *prLifecycleFixture, taskID string, output []byte, err error) (string, error) {
	t.Helper()
	if err != nil && !strings.Contains(string(output), `"teardown_in_progress"`) {
		task, taskErr := f.db.Task(context.Background(), f.project.ID, taskID)
		stateRaceDuringTeardown := strings.Contains(string(output), "Task state changed concurrently") && taskErr == nil && (legacyState(task) == stateMerged || legacyState(task) == stateTornDown)
		if !stateRaceDuringTeardown {
			return "", fmt.Errorf("posse status %s: %w\n%s\nTask=%#v (%v)", taskID, err, output, task, taskErr)
		}
	}
	if !waitForCondition(30*time.Second, func() bool {
		task, taskErr := f.db.Task(context.Background(), f.project.ID, taskID)
		return taskErr == nil && legacyState(task) == stateTornDown
	}) {
		task, taskErr := f.db.Task(context.Background(), f.project.ID, taskID)
		notices, noticeErr := f.db.Notices(context.Background(), f.project.ID, false)
		return "", fmt.Errorf("Task %s Teardown did not finish: task=%#v taskErr=%v Notices=%#v noticeErr=%v show=%s", taskID, task, taskErr, notices, noticeErr, output)
	}
	command := exec.Command(f.binary, "status", taskID)
	command.Dir, command.Env = f.repo, f.leadEnv
	result, err := command.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("posse status %s after Teardown: %w\n%s", taskID, err, result)
	}
	return string(result), nil
}

type multiMemberForgeFixture struct {
	binDir, binary, home, workspace, logPath string
	env                                      []string
}

func newMultiMemberForgeFixture(t *testing.T) multiMemberForgeFixture {
	root := newFixtureRoot(t, herdr.TestRootName())
	binDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	env := isolatedE2EEnv(t, root)
	env = setEnv(env, "POSSE_TEST_ROOT", root)
	env = setEnv(env, "PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if _, err := herdr.WriteIsolatedConfig(root); err != nil {
		t.Fatal(err)
	}
	client := &herdr.Client{Binary: "herdr", Env: append([]string(nil), env...)}
	startServer(t, client)

	logPath := filepath.Join(root, "forge-probes.log")
	for _, cli := range []string{"glab", "gh"} {
		script := "#!/bin/sh\nprintf '%s %s\\n' '" + cli + "' \"$*\" >> \"" + logPath + "\"\nexit 1\n"
		if err := os.WriteFile(filepath.Join(binDir, cli), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	workspace := filepath.Join(root, "shop-platform")
	members := []string{"api", "frontend", "worker", "tools"}
	repos := make([]store.ProjectRepo, 0, len(members))
	for _, member := range members {
		repo := filepath.Join(workspace, member)
		if err := os.MkdirAll(repo, 0o700); err != nil {
			t.Fatal(err)
		}
		gitTest(t, env, repo, "init", "-q", "-b", "main")
		gitTest(t, env, repo, "config", "user.name", "Posse E2E")
		gitTest(t, env, repo, "config", "user.email", "posse-e2e@example.test")
		if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte(member+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		gitTest(t, env, repo, "add", "README.md")
		gitTest(t, env, repo, "commit", "-qm", "fixture")
		gitTest(t, env, repo, "remote", "add", "origin", "https://git.paas.vn/acme/"+member+".git")
		repos = append(repos, store.ProjectRepo{Name: member, Path: member, DefaultBranch: "main", Status: store.RepoActive, OriginHost: "git.paas.vn"})
	}

	home := filepath.Join(root, "posse")
	if err := os.MkdirAll(filepath.Join(home, "projects", "shop-platform"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("delivery = \"pr\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	project, err := db.CreateWorkspaceProject(context.Background(), "shop-platform", workspace, repos)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	if err := db.RecordCheckoutAttempt(context.Background(), project.ID, now); err != nil {
		t.Fatal(err)
	}
	for _, member := range members {
		if err := db.RecordRepoCheckout(context.Background(), project.ID, member, now, "current", ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	binary := filepath.Join(binDir, "posse")
	build := exec.Command("go", "build", "-o", binary, "./cmd/posse")
	build.Dir = moduleRoot(t)
	build.Env = env
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build posse: %v\n%s", err, output)
	}
	return multiMemberForgeFixture{binDir: binDir, binary: binary, home: home, workspace: workspace, logPath: logPath, env: env}
}

func (p *fakeAgentProcess) alive() bool {
	select {
	case <-p.exited:
		return false
	default:
		return true
	}
}

func (p *fakeAgentProcess) kill() {
	_ = syscall.Kill(-p.pid, syscall.SIGKILL)
	<-p.exited
}

func (s *fakeHerdrSession) call(method string, params map[string]any) (any, *herdr.APIError) {
	s.mu.Lock()
	defer s.mu.Unlock()
	stringParam := func(key string) string {
		value, _ := params[key].(string)
		return value
	}
	newID := func(prefix string) string {
		s.sequence++
		return fmt.Sprintf("%s-%d", prefix, s.sequence)
	}
	if !herdr.APIMethods[method] {
		return nil, &herdr.APIError{Code: "invalid_request", Message: "unknown Herdr method " + method}
	}
	switch method {
	case "session.snapshot":
		for paneID, shell := range s.shells {
			if shell.alive() {
				continue
			}
			workspaceID := s.panes[paneID].WorkspaceID
			delete(s.panes, paneID)
			s.forgetAgent(paneID)
			delete(s.shells, paneID)
			workspaceHasPanes := false
			for _, pane := range s.panes {
				if pane.WorkspaceID == workspaceID {
					workspaceHasPanes = true
					break
				}
			}
			if !workspaceHasPanes {
				delete(s.workspaces, workspaceID)
			}
		}
		panes := make([]herdr.Pane, 0, len(s.panes))
		for _, pane := range s.panes {
			panes = append(panes, pane)
		}
		return herdr.Snapshot{Type: "session_snapshot", Version: "1", ServerStartedAt: s.serverAt, Protocol: herdr.MinimumProtocol, Workspaces: mapValues(s.workspaces), Panes: panes, Agents: mapAgentValues(s.agents)}, nil
	case "workspace.create":
		s.workspaceCreates++
		workspaceID, paneID, tabID := newID("workspace"), newID("pane"), newID("tab")
		workspace := herdr.Workspace{WorkspaceID: workspaceID, Label: stringParam("label"), Root: stringParam("cwd")}
		s.workspaces[workspaceID] = workspace
		cwd := stringParam("cwd")
		s.panes[paneID] = herdr.Pane{PaneID: paneID, WorkspaceID: workspaceID, TabID: tabID, Label: stringParam("label"), CWD: cwd}
		if err := s.spawnShell(paneID, cwd); err != nil {
			return nil, &herdr.APIError{Code: "shell_start_failed", Message: err.Error()}
		}
		return map[string]any{"workspace": map[string]any{"workspace_id": workspaceID}, "root_pane": map[string]any{"pane_id": paneID, "tab_id": tabID}}, nil
	case "worktree.open":
		workspaceID, paneID, tabID := newID("workspace"), newID("pane"), newID("tab")
		workspace := herdr.Workspace{WorkspaceID: workspaceID, Label: stringParam("label"), Root: stringParam("path")}
		workspace.Worktree.CheckoutPath = stringParam("path")
		s.workspaces[workspaceID] = workspace
		cwd := stringParam("path")
		s.panes[paneID] = herdr.Pane{PaneID: paneID, WorkspaceID: workspaceID, TabID: tabID, Label: stringParam("label"), CWD: cwd}
		if err := s.spawnShell(paneID, cwd); err != nil {
			return nil, &herdr.APIError{Code: "shell_start_failed", Message: err.Error()}
		}
		return map[string]any{"workspace": map[string]any{"workspace_id": workspaceID}, "root_pane": map[string]any{"pane_id": paneID, "tab_id": tabID}}, nil
	case "tab.create":
		// Like Herdr, the label names the tab; the root pane starts unlabeled.
		workspaceID, paneID, tabID := stringParam("workspace_id"), newID("pane"), newID("tab")
		if _, ok := s.workspaces[workspaceID]; !ok {
			return nil, &herdr.APIError{Code: "workspace_not_found", Message: "workspace " + workspaceID + " not found"}
		}
		cwd := stringParam("cwd")
		s.panes[paneID] = herdr.Pane{PaneID: paneID, WorkspaceID: workspaceID, TabID: tabID, CWD: cwd}
		if err := s.spawnShell(paneID, cwd); err != nil {
			return nil, &herdr.APIError{Code: "shell_start_failed", Message: err.Error()}
		}
		return map[string]any{"tab": map[string]any{"tab_id": tabID, "workspace_id": workspaceID}, "root_pane": map[string]any{"pane_id": paneID, "tab_id": tabID, "workspace_id": workspaceID}}, nil
	case "tab.close":
		tabID, closed := stringParam("tab_id"), false
		for paneID, pane := range s.panes {
			if pane.TabID == tabID {
				delete(s.panes, paneID)
				s.forgetAgent(paneID)
				s.forgetShell(paneID)
				closed = true
			}
		}
		if !closed {
			return nil, &herdr.APIError{Code: "tab_not_found", Message: "tab " + tabID + " not found"}
		}
		return map[string]any{}, nil
	case "pane.rename":
		paneID := stringParam("pane_id")
		pane := s.panes[paneID]
		pane.Label = stringParam("label")
		s.panes[paneID] = pane
		return map[string]any{}, nil
	case "workspace.rename":
		workspaceID := stringParam("workspace_id")
		workspace := s.workspaces[workspaceID]
		workspace.Label = stringParam("label")
		s.workspaces[workspaceID] = workspace
		return map[string]any{}, nil
	case "tab.rename":
		return map[string]any{}, nil
	case "agent.start":
		s.agentStartNames = append(s.agentStartNames, stringParam("name"))
		if s.agentStartGate != nil {
			<-s.agentStartGate
		}
		paneID := stringParam("pane_id")
		pane := s.panes[paneID]
		pane.Agent, pane.AgentStatus = stringParam("kind"), "idle"
		s.panes[paneID] = pane
		s.agents[paneID] = herdr.Agent{Name: stringParam("name"), PaneID: paneID, Kind: stringParam("kind"), Agent: stringParam("kind"), Status: "idle", AgentStatus: "idle"}
		process, err := startFakeAgentProcess(pane.CWD)
		if err != nil {
			return nil, &herdr.APIError{Code: "agent_start_failed", Message: err.Error()}
		}
		s.processes[paneID] = process
		return map[string]any{}, nil
	case "agent.get":
		agent, ok := s.agents[stringParam("target")]
		if !ok {
			return nil, &herdr.APIError{Code: "agent_not_found", Message: "agent not found"}
		}
		return map[string]any{"agent": map[string]any{"agent_status": agent.AgentStatus, "interactive_ready": true, "launch_pending": false}}, nil
	case "pane.process_info":
		paneID := stringParam("pane_id")
		pane, found := s.panes[paneID]
		if !found {
			return nil, &herdr.APIError{Code: "pane_not_found", Message: "pane " + paneID + " not found"}
		}
		shell := s.shells[paneID]
		if shell == nil || !shell.alive() {
			return nil, &herdr.APIError{Code: "pane_process_unavailable", Message: "pane shell is no longer running"}
		}
		if process := s.processes[paneID]; process != nil && !process.alive() {
			s.forgetAgent(paneID)
			pane.Agent, pane.AgentStatus = "", ""
			s.panes[paneID] = pane
		}
		foreground := shell.pid
		foregroundName := "shell"
		if process := s.processes[paneID]; process != nil && process.alive() {
			foreground, foregroundName = process.pid, pane.Agent
		}
		return map[string]any{"process_info": map[string]any{
			"pane_id": paneID, "foreground_process_group_id": foreground, "shell_pid": shell.pid,
			"foreground_processes": []map[string]any{{"pid": foreground, "name": foregroundName, "cwd": pane.CWD}},
		}}, nil
	case "pane.clear_agent_authority":
		paneID := stringParam("pane_id")
		delete(s.agents, paneID)
		pane := s.panes[paneID]
		pane.Agent, pane.AgentStatus = "", ""
		s.panes[paneID] = pane
		return map[string]any{}, nil
	case "pane.close":
		paneID := stringParam("pane_id")
		delete(s.panes, paneID)
		s.forgetAgent(paneID)
		s.forgetShell(paneID)
		return map[string]any{}, nil
	case "workspace.close":
		workspaceID := stringParam("workspace_id")
		delete(s.workspaces, workspaceID)
		for paneID, pane := range s.panes {
			if pane.WorkspaceID == workspaceID {
				delete(s.panes, paneID)
				s.forgetAgent(paneID)
				s.forgetShell(paneID)
			}
		}
		return map[string]any{}, nil
	case "pane.read":
		return map[string]any{"text": ""}, nil
	case "agent.prompt":
		if stringParam("text") == "/exit" || stringParam("text") == "/quit" {
			paneID := stringParam("target")
			s.forgetAgent(paneID)
			pane := s.panes[paneID]
			pane.Agent, pane.AgentStatus = "", ""
			s.panes[paneID] = pane
			return map[string]any{}, nil
		}
		if s.promptGate != nil && strings.HasPrefix(stringParam("text"), "Read ") {
			gate := s.promptGate
			s.mu.Unlock()
			<-gate
			s.mu.Lock()
		}
		if s.promptError != nil && strings.HasPrefix(stringParam("text"), "Read ") {
			return nil, s.promptError
		}
		s.prompts = append(s.prompts, stringParam("text"))
		s.promptTargets = append(s.promptTargets, stringParam("target"))
		return map[string]any{}, nil
	case "agent.send_keys", "pane.send_input", "pane.report_metadata", "workspace.report_metadata", "notification.show":
		return map[string]any{}, nil
	default:
		return nil, &herdr.APIError{Code: "unsupported_test_method", Message: method}
	}
}

func (s *fakeHerdrSession) createWorkspace(path, label string) (workspaceResult, error) {
	result, apiErr := s.call("workspace.create", map[string]any{"cwd": path, "label": label})
	if apiErr != nil {
		return workspaceResult{}, fmt.Errorf("create fake workspace: %s", apiErr.Message)
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		return workspaceResult{}, err
	}
	var response workspaceResult
	err = json.Unmarshal(encoded, &response)
	return response, err
}

func (s *fakeHerdrSession) forgetAgent(paneID string) {
	delete(s.agents, paneID)
	if process := s.processes[paneID]; process != nil {
		process.kill()
		delete(s.processes, paneID)
	}
}

func (s *fakeHerdrSession) forgetShell(paneID string) {
	if shell := s.shells[paneID]; shell != nil {
		shell.kill()
		delete(s.shells, paneID)
	}
}

func (s *fakeHerdrSession) handle(connection net.Conn) {
	defer connection.Close()
	var request herdr.APIRequest
	if err := json.NewDecoder(bufio.NewReader(connection)).Decode(&request); err != nil {
		return
	}
	select {
	case s.requests <- request.Method:
	default:
	}
	result, apiErr := s.call(request.Method, request.Params)
	response := herdr.APIResponse{ID: request.ID}
	if apiErr != nil {
		response.Error = apiErr
	} else {
		response.Result, _ = json.Marshal(result)
	}
	_ = json.NewEncoder(connection).Encode(response)
}

func (s *fakeHerdrSession) serve() {
	for {
		connection, err := s.listener.Accept()
		if err != nil {
			return
		}
		go s.handle(connection)
	}
}

func (s *fakeHerdrSession) spawnShell(paneID, cwd string) error {
	shell, err := startFakeAgentProcess(cwd)
	if err != nil {
		return err
	}
	s.shells[paneID] = shell
	return nil
}

func createWorkspace(client *herdr.Client, root string) (workspaceResult, error) {
	raw, err := client.Call(context.Background(), "workspace.create", map[string]any{"cwd": root, "label": "posse-e2e", "focus": false})
	if err != nil {
		return workspaceResult{}, err
	}
	var result workspaceResult
	err = json.Unmarshal(raw, &result)
	return result, err
}

func fixtureEnvironmentBelongsToRoot(environ []byte, root, resolvedRoot string) bool {
	procFDPrefix := fmt.Sprintf("/proc/%d/fd/", os.Getpid())
	for _, item := range strings.Split(string(environ), "\x00") {
		key, value, found := strings.Cut(item, "=")
		if !found {
			continue
		}
		switch key {
		case "POSSE_HOME":
			if pathWithinRoot(root, value) {
				return true
			}
		case "POSSE_TEST_ROOT":
			if value == root {
				return true
			}
			if strings.HasPrefix(value, procFDPrefix) {
				if resolved, err := filepath.EvalSymlinks(value); err == nil && resolved == resolvedRoot {
					return true
				}
			}
		case "XDG_CONFIG_HOME":
			if value == filepath.Join(root, "xdg") {
				return true
			}
			if strings.HasPrefix(value, procFDPrefix) {
				if resolved, err := filepath.EvalSymlinks(value); err == nil && resolved == filepath.Join(resolvedRoot, "xdg") {
					return true
				}
			}
		}
	}
	return false
}

func fixturePrefix(suffix string) string {
	prefix := os.Getenv("POSSE_E2E_TMP_PREFIX")
	if prefix == "" {
		prefix = "posse-e2e-"
	}
	return prefix + suffix
}

func fixtureProcessAlive(root string) (bool, error) {
	if runtime.GOOS != "linux" {
		return true, nil // Cannot prove an orphan is inactive without procfs.
	}
	processes, err := os.ReadDir("/proc")
	if err != nil {
		return false, err
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return false, err
	}
	for _, process := range processes {
		if !process.IsDir() || strings.Trim(process.Name(), "0123456789") != "" {
			continue
		}
		processPath := filepath.Join("/proc", process.Name())
		if state := e2eProcessState(processPath); state == 'Z' || state == 'X' {
			continue
		}
		environ, err := os.ReadFile(filepath.Join(processPath, "environ"))
		if err != nil { // Exited or not owned by this user.
			continue
		}
		if fixtureEnvironmentBelongsToRoot(environ, root, resolvedRoot) {
			return true, nil
		}
	}
	return false, nil
}

func fixtureProcessDetails(root string) ([]string, error) {
	if runtime.GOOS != "linux" {
		return nil, nil
	}
	processes, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, err
	}
	var details []string
	for _, process := range processes {
		if !process.IsDir() || strings.Trim(process.Name(), "0123456789") != "" {
			continue
		}
		environ, err := os.ReadFile(filepath.Join("/proc", process.Name(), "environ"))
		if err != nil {
			continue
		}
		if !fixtureEnvironmentBelongsToRoot(environ, root, resolvedRoot) {
			continue
		}
		cmdline, _ := os.ReadFile(filepath.Join("/proc", process.Name(), "cmdline"))
		args := strings.Fields(strings.ReplaceAll(string(cmdline), "\x00", " "))
		if len(args) > 2 {
			args = args[:2]
		}
		command := strings.Join(args, " ")
		details = append(details, process.Name()+": "+command)
	}
	return details, nil
}

func gitCommand(env []string, cwd string, args ...string) (string, error) {
	stdout, stderr, err := gitCommandOutput(env, cwd, args...)
	if err != nil {
		return stdout + stderr, err
	}
	return stdout, nil
}

func gitCommandOutput(env []string, cwd string, args ...string) (string, string, error) {
	command := exec.Command("git", append([]string{"-C", cwd}, args...)...)
	command.Env = env
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	err := command.Run()
	return stdout.String(), stderr.String(), err
}

func gitTest(t *testing.T, env []string, cwd string, args ...string) string {
	t.Helper()
	stdout, stderr, err := gitCommandOutput(env, cwd, args...)
	if err != nil {
		t.Fatalf("git %s: %v\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), err, stdout, stderr)
	}
	return stdout
}

func newFakeHerdrSession(t *testing.T, socketPath string) *fakeHerdrSession {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(socketPath), 0o700); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	session := &fakeHerdrSession{listener: listener, serverAt: "e2e-server-generation", requests: make(chan string, 512), workspaces: map[string]herdr.Workspace{}, panes: map[string]herdr.Pane{}, agents: map[string]herdr.Agent{}, processes: map[string]*fakeAgentProcess{}, shells: map[string]*fakeAgentProcess{}}
	t.Cleanup(func() {
		_ = listener.Close()
		session.mu.Lock()
		defer session.mu.Unlock()
		for paneID := range session.processes {
			session.forgetAgent(paneID)
		}
		for paneID := range session.shells {
			session.forgetShell(paneID)
		}
	})
	go session.serve()
	return session
}

func newFixtureRoot(t *testing.T, prefix string) string {
	t.Helper()
	parent := os.Getenv("TMPDIR")
	if parent == "" {
		parent = os.TempDir()
	}
	if configuredRoot := os.Getenv("POSSE_E2E_TMP_ROOT"); configuredRoot != "" {
		if !validTaskScratchRootPath(configuredRoot) {
			t.Fatalf("unsafe POSSE_E2E_TMP_ROOT: %q", configuredRoot)
		}
		if _, err := os.Lstat(configuredRoot); errors.Is(err, os.ErrNotExist) {
			if err := os.Mkdir(configuredRoot, 0o700); err != nil {
				t.Fatalf("create isolated E2E scratch root %s: %v", configuredRoot, err)
			}
		} else if err != nil {
			t.Fatalf("inspect isolated E2E scratch root %s: %v", configuredRoot, err)
		}
		if !validTaskScratchRoot(configuredRoot) {
			t.Fatalf("unsafe POSSE_E2E_TMP_ROOT: %q", configuredRoot)
		}
		parent = configuredRoot
		if tmpDir := os.Getenv("TMPDIR"); tmpDir != "" {
			if absolute, err := filepath.Abs(tmpDir); err == nil {
				if resolved, err := filepath.EvalSymlinks(absolute); err == nil && pathWithinRoot(configuredRoot, resolved) {
					parent = resolved
				}
			}
		}
	} else if isTaskScratchRoot(parent) {
		if !validTaskScratchRoot(parent) {
			t.Fatalf("unsafe Task scratch TMPDIR: %q", parent)
		}
		t.Setenv("POSSE_E2E_TMP_ROOT", parent)
	}
	return newFixtureRootAt(t, parent, prefix)
}

func newFixtureRootAt(t *testing.T, parent, prefix string) string {
	t.Helper()
	// Installed-binary fixtures need a path outside /tmp, but must still
	// honor a Worker's non-/tmp scratch directory when one is supplied.
	if temporary := os.TempDir(); parent == "/var/tmp" && temporary != "/tmp" && !strings.HasPrefix(temporary, "/tmp/") {
		parent = temporary
		if os.Getenv("POSSE_E2E_TMP_ROOT") == "" && isTaskScratchRoot(parent) {
			if !validTaskScratchRoot(parent) {
				t.Fatalf("unsafe Task scratch TMPDIR: %q", parent)
			}
			t.Setenv("POSSE_E2E_TMP_ROOT", parent)
		}
	}
	configuredRoot := filepath.Clean(os.Getenv("POSSE_E2E_TMP_ROOT"))
	parent, err := filepath.Abs(parent)
	if err != nil {
		t.Fatalf("resolve E2E fixture parent: %v", err)
	}
	parent = filepath.Clean(parent)
	customRoot := configuredRoot != "." && validTaskScratchRoot(configuredRoot) && pathWithinRoot(configuredRoot, parent)
	parentIsTemp := parent == "/tmp" || parent == "/var/tmp" || customRoot
	if (!parentIsTemp && !customRoot) || !strings.HasPrefix(prefix, "posse-e2e-") {
		t.Fatalf("unsafe E2E fixture parent/prefix: %q, %q", parent, prefix)
	}
	resolvedParent, err := filepath.EvalSymlinks(parent)
	if err != nil {
		t.Fatalf("resolve E2E fixture parent %s: %v", parent, err)
	}
	insideTemp := false
	for _, tempRoot := range []string{"/tmp", "/var/tmp"} {
		relative, err := filepath.Rel(tempRoot, resolvedParent)
		if err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			insideTemp = true
			break
		}
	}
	if !insideTemp && !customRoot || !strings.HasPrefix(prefix, "posse-e2e-") {
		t.Fatalf("unsafe E2E fixture parent/prefix: %q, %q", parent, prefix)
	}
	if err := reclaimAbandonedFixtures(parent); err != nil {
		t.Fatalf("reclaim abandoned E2E fixtures: %v", err)
	}
	root, err := os.MkdirTemp(parent, prefix)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := os.OpenFile(filepath.Join(root, fixtureLockName), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err == nil {
		err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX)
	}
	if err != nil {
		if lock != nil {
			_ = lock.Close()
		}
		_ = os.RemoveAll(root)
		t.Fatalf("lock E2E fixture %s: %v", root, err)
	}
	t.Cleanup(func() {
		// A Herdr plugin can still be finishing a Posse command after the
		// server stops. Wait for fixture processes to exit before removing
		// their database, or a late backup write can race RemoveAll.
		canRemove := true
		if runtime.GOOS == "linux" {
			servers, err := fixtureHerdrServerProcesses(root)
			if err != nil {
				t.Errorf("inspect isolated Herdr servers for %s: %v", root, err)
			} else if len(servers) > 0 {
				t.Errorf("isolated Herdr servers survived fixture cleanup: %+v", servers)
				if err := stopFixtureHerdrServerProcesses(root, 3*time.Second); err != nil {
					t.Errorf("stop isolated Herdr servers for %s: %v", root, err)
				}
			}
			if err := stopFixtureWatchRuntimes(root); err != nil {
				t.Errorf("stop isolated fixture Watches for %s: %v", root, err)
				canRemove = false
			}
			deadline := time.Now().Add(10 * time.Second)
			for {
				active, err := fixtureProcessAlive(root)
				if err != nil {
					t.Errorf("inspect E2E fixture processes %s: %v", root, err)
					break
				}
				if !active {
					break
				}
				if time.Now().After(deadline) {
					processes, processErr := fixtureProcessDetails(root)
					t.Errorf("E2E fixture processes still running for %s: %v (inspect: %v)", root, processes, processErr)
					canRemove = false
					break
				}
				time.Sleep(50 * time.Millisecond)
			}
		}
		if !canRemove {
			_ = lock.Close()
			return
		}
		socketPath := herdr.IsolatedTestSocketPath(root)
		if err := os.Remove(socketPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Errorf("remove isolated Herdr socket for %s: %v", root, err)
		}
		socketDir := filepath.Dir(socketPath)
		if socketDir != filepath.Join(root, "xdg", "herdr") {
			if err := os.RemoveAll(socketDir); err != nil {
				t.Errorf("remove isolated Herdr socket directory for %s: %v", root, err)
			}
		}
		if err := removeFixtureRoot(root); err != nil {
			t.Errorf("remove E2E fixture %s: %v", root, err)
		}
		_ = lock.Close()
	})
	return root
}

func reclaimAbandonedFixtures(parent string) error {
	entries, err := os.ReadDir(parent)
	if err != nil {
		return err
	}
	prefix := fixturePrefix("")
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), prefix) {
			continue
		}
		root := filepath.Join(parent, entry.Name())
		marker := filepath.Join(root, fixtureLockName)
		info, err := os.Lstat(marker)
		if errors.Is(err, os.ErrNotExist) {
			continue // Older or unrelated roots are not ours to reclaim.
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		lock, err := os.OpenFile(marker, os.O_RDWR, 0)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			_ = lock.Close()
			if errors.Is(err, syscall.EWOULDBLOCK) {
				continue // A concurrent test owns this root.
			}
			return fmt.Errorf("lock %s: %w", root, err)
		}
		active, err := fixtureProcessAlive(root)
		if err == nil && !active {
			err = removeFixtureRoot(root)
		}
		_ = lock.Close()
		if err != nil {
			return fmt.Errorf("reclaim %s: %w", root, err)
		}
	}
	return nil
}

func removeFixtureRoot(root string) error {
	deadline := time.Now().Add(2 * time.Second)
	for {
		if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !entry.IsDir() {
				return nil
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if info.Mode().Perm()&0o700 != 0o700 {
				return os.Chmod(path, info.Mode().Perm()|0o700)
			}
			return nil
		}); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		err := os.RemoveAll(root)
		if err == nil || (!errors.Is(err, syscall.ENOTEMPTY) && !errors.Is(err, syscall.EEXIST)) || time.Now().After(deadline) {
			return err
		}
		// A finishing Herdr hook can recreate its SQLite state while RemoveAll
		// walks the root. Retry that narrow race, but report persistent writers.
		time.Sleep(20 * time.Millisecond)
	}
}

type fakeAgentProcess struct {
	pid    int
	exited chan struct{}
}

type fakeHerdrSession struct {
	mu              sync.Mutex
	listener        net.Listener
	serverAt        string
	sequence        int
	requests        chan string
	prompts         []string
	promptTargets   []string
	agentStartGate  chan struct{}
	agentStartNames []string
	promptError     *herdr.APIError
	promptGate      chan struct{}
	// workspaceCreates counts top-level workspace.create requests, not linked worktree opens.
	workspaceCreates int
	workspaces       map[string]herdr.Workspace
	panes            map[string]herdr.Pane
	agents           map[string]herdr.Agent
	// processes and shells are real processes in their pane CWDs, so teardown
	// exercises process identity and Herdr's natural pane removal.
	processes map[string]*fakeAgentProcess
	shells    map[string]*fakeAgentProcess
}

type workspaceResult struct {
	Workspace struct {
		WorkspaceID string `json:"workspace_id"`
	} `json:"workspace"`
	RootPane struct {
		PaneID string `json:"pane_id"`
		TabID  string `json:"tab_id"`
	} `json:"root_pane"`
}

var e2eGoCache struct {
	sync.Once
	mod, build string
	err        error
}
