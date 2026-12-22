package app

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/herdr"
)

func TestOpenCodeRestartExportsInlinePluginOnlyToLeadShell(t *testing.T) {
	fake := herdr.NewFake()
	service := testService(t.TempDir(), fake)
	value := `{"plugin":["file:///tmp/lead's-plugin.js"]}`
	if err := service.launchAgent(context.Background(), "w1:p1", "lead", "opencode", nil, map[string]string{"OPENCODE_CONFIG_CONTENT": value}, filepath.Join(t.TempDir(), "lead-launch.sh")); err != nil {
		t.Fatal(err)
	}
	if len(fake.Calls) != 2 || fake.Calls[0].Method != "pane.send_input" || fake.Calls[0].Params["pane_id"] != "w1:p1" || !strings.Contains(fake.Calls[0].Params["text"].(string), `lead'"'"'s-plugin`) {
		t.Fatalf("Lead shell export = %#v", fake.Calls)
	}
}

func TestLeadPaneIsShellUsesProcessInfoWhenHerdrAgentStatusIsUnknown(t *testing.T) {
	fake := herdr.NewFake()
	fake.SnapshotValue = herdr.Snapshot{Panes: []herdr.Pane{{PaneID: "w1:p1", Agent: "claude", AgentStatus: "unknown"}}}
	fake.Results["pane.process_info"] = json.RawMessage(`{"process_info":{"pane_id":"w1:p1","shell_pid":42,"foreground_process_group_id":42}}`)
	service := testService(t.TempDir(), fake)
	if !service.leadPaneIsShell(context.Background(), "w1:p1") {
		t.Fatal("pane process info showed the shell in the foreground, but the stale Herdr agent record was treated as active")
	}
}

func TestLeadPaneIsShellWhenHerdrStillReportsIdleAgentAfterExit(t *testing.T) {
	fake := herdr.NewFake()
	fake.SnapshotValue = herdr.Snapshot{Panes: []herdr.Pane{{PaneID: "w1:p1", Agent: "claude", AgentStatus: "idle"}}}
	fake.Results["pane.process_info"] = json.RawMessage(`{"process_info":{"pane_id":"w1:p1","shell_pid":42,"foreground_process_group_id":42}}`)
	service := testService(t.TempDir(), fake)
	if !service.leadPaneIsShell(context.Background(), "w1:p1") {
		t.Fatal("pane process info showed the shell in the foreground, but the idle Herdr agent record was treated as active")
	}
}

func TestLeadPaneIsNotShellWhenUnknownAgentStillOwnsForeground(t *testing.T) {
	fake := herdr.NewFake()
	fake.SnapshotValue = herdr.Snapshot{Panes: []herdr.Pane{{PaneID: "w1:p1", Agent: "claude", AgentStatus: "unknown"}}}
	fake.Results["pane.process_info"] = json.RawMessage(`{"process_info":{"pane_id":"w1:p1","shell_pid":42,"foreground_process_group_id":43}}`)
	service := testService(t.TempDir(), fake)
	if service.leadPaneIsShell(context.Background(), "w1:p1") {
		t.Fatal("pane process info showed a foreground process distinct from the shell, but it was treated as a shell")
	}
}

func TestStopLeadAgentContinuesAfterHerdrReportsAgentNotReady(t *testing.T) {
	fake := herdr.NewFake()
	fake.SnapshotValue = herdr.Snapshot{Panes: []herdr.Pane{{PaneID: "w1:p1", Agent: "pi", AgentStatus: "working"}}}
	fake.ErrorQueue["agent.send_keys"] = []error{&herdr.Error{Code: "agent_not_ready", Message: "agent is no longer active"}, nil}
	adapter := &promptExitAdapter{Fake: fake}
	service := testService(t.TempDir(), adapter)
	if err := service.stopLeadAgent(context.Background(), "w1:p1", "pi"); err != nil {
		t.Fatalf("stop Lead after agent became inactive during interrupt: %v", err)
	}
	if fake.CallCount("agent.send_keys") != 2 || fake.CallCount("agent.prompt") != 1 {
		t.Fatalf("agent exit did not continue through the harness fallback: %#v", fake.Calls)
	}
}

func TestStopLeadAgentUsesHarnessExitCommandAfterInterrupt(t *testing.T) {
	fake := herdr.NewFake()
	fake.SnapshotValue = herdr.Snapshot{Panes: []herdr.Pane{{PaneID: "w1:p1", Agent: "pi", AgentStatus: "working"}}}
	adapter := &promptExitAdapter{Fake: fake}
	service := testService(t.TempDir(), adapter)
	if err := service.stopLeadAgent(context.Background(), "w1:p1", "pi"); err != nil {
		t.Fatal(err)
	}
	if fake.CallCount("agent.send_keys") != 2 || fake.CallCount("agent.prompt") != 1 {
		t.Fatalf("agent exit did not interrupt, request a harness exit, and wait for shell: %#v", fake.Calls)
	}
	for _, call := range fake.Calls {
		if call.Method == "agent.prompt" && (call.Params["target"] != "w1:p1" || call.Params["text"] != "/quit") {
			t.Fatalf("Pi exit request = %#v", call)
		}
	}
}

type promptExitAdapter struct {
	*herdr.Fake
	exited bool
}

func (a *promptExitAdapter) Call(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
	result, err := a.Fake.Call(ctx, method, params)
	if method == "agent.prompt" {
		a.exited = true
	}
	return result, err
}

type shellAfterInterruptAdapter struct{ *herdr.Fake }

func (a *promptExitAdapter) Snapshot(ctx context.Context) (herdr.Snapshot, error) {
	snapshot, err := a.Fake.Snapshot(ctx)
	if err != nil || !a.exited {
		return snapshot, err
	}
	for index := range snapshot.Panes {
		snapshot.Panes[index].Agent = ""
		snapshot.Panes[index].AgentStatus = "unknown"
	}
	return snapshot, nil
}

func (a shellAfterInterruptAdapter) Snapshot(context.Context) (herdr.Snapshot, error) {
	snapshot := a.SnapshotValue
	for index := range snapshot.Panes {
		snapshot.Panes[index].Agent = ""
		snapshot.Panes[index].AgentStatus = "unknown"
	}
	return snapshot, nil
}
