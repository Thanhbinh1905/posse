//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

func TestRestoreStartsFreshClaudeWhenRecordedSessionIsUnavailable(t *testing.T) {
	f := newWorkerTabsFixture(t)
	db, err := store.Open(f.home)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetProjectLeadAgent(context.Background(), f.projectID, store.LeadAgent{Kind: "claude", Session: "codex-uuid"}); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(envValue(f.env, "CLAUDE_CONFIG_DIR"), "projects"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := db.SetProjectLead(context.Background(), f.projectID, f.userBefore.Workspace.WorkspaceID, f.userBefore.RootPane.PaneID, "posse:shop:lead"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := f.client.Call(context.Background(), "pane.close", map[string]any{"pane_id": f.leadPaneID}); err != nil {
		t.Fatal(err)
	}
	f.leadPaneID, f.leadWorkspaceID = f.userBefore.RootPane.PaneID, f.userBefore.Workspace.WorkspaceID
	argsPath := filepath.Join(f.root, "claude-args")
	script := `#!/bin/sh
printf '%s\n' "$@" > "$POSSE_TEST_ROOT/claude-args"
herdr pane report-agent "$HERDR_PANE_ID" --source posse.fake --agent claude --state idle >/dev/null 2>&1
IFS= read -r prompt || exit 0
herdr pane report-agent "$HERDR_PANE_ID" --source posse.fake --agent claude --state working >/dev/null 2>&1
while :; do sleep 1; done
`
	if err := os.WriteFile(filepath.Join(f.root, "bin", "claude"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	runPosse(t, f.binary, f.repo, f.userPaneEnv(f.userBefore), "up", "--claude")
	args, err := os.ReadFile(argsPath)
	if err != nil {
		t.Fatalf("Claude was not launched: %v", err)
	}
	if strings.Contains(string(args), "--resume") || strings.Contains(string(args), "codex-uuid") {
		t.Fatalf("Claude resumed an unavailable session: %s", args)
	}
}

func TestRestorePreservesLateFailedSignal(t *testing.T) {
	t.Parallel()
	h := newIntentCLIHarness(t)
	f := h.newProject(t, "late-failed")
	if _, err := f.addChangeTask(t, stateWorking); err != nil {
		t.Fatal(err)
	}
	if err := f.attachTaskPane(t, "t1", true); err != nil {
		t.Fatal(err)
	}
	if code, out := f.run(t, "", "status"); code != 0 {
		t.Fatalf("setup: %d %s", code, out)
	}
	gate := make(chan struct{})
	h.session.mu.Lock()
	h.session.serverAt += "-restart"
	h.session.promptGate = gate
	h.session.mu.Unlock()
	f.env = setEnv(f.env, "HERDR_PLUGIN_EVENT_JSON", fmt.Sprintf(`{"event":"pane.agent_status_changed","data":{"pane_id":%q,"agent_status":"working"}}`, f.project.LeadPaneID))
	command := exec.Command(h.binary, "up", "--all")
	command.Dir, command.Env = f.repo, f.env
	var output bytes.Buffer
	command.Stdout, command.Stderr = &output, &output
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = command.Process.Kill() })
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	waitForRecoveryRequest(t, h.session.requests, "agent.prompt")
	if err := f.openDB(t, func(db *store.DB) error {
		return declareForTest(context.Background(), db, f.taskDBID, "failed")
	}); err != nil {
		t.Fatal(err)
	}
	close(gate)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("up --all: %v %s", err, output.String())
		}
	case <-time.After(15 * time.Second):
		t.Fatal("recovery did not finish")
	}
	if err := f.openDB(t, func(db *store.DB) error {
		task, err := db.Task(context.Background(), f.project.ID, "t1")
		if err == nil && legacyState(task) != stateFailed {
			return fmt.Errorf("restore revived a failed Worker: %s", task.State)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestExplicitRelaunchSettlesPendingRecovery(t *testing.T) {
	t.Parallel()
	h := newIntentCLIHarness(t)
	f := h.newProject(t, "explicit-pending")
	if _, err := f.addChangeTask(t, stateWorking); err != nil {
		t.Fatal(err)
	}
	if err := f.attachTaskPane(t, "t1", true); err != nil {
		t.Fatal(err)
	}
	if code, out := f.run(t, "", "status"); code != 0 {
		t.Fatalf("setup: %d %s", code, out)
	}
	h.session.mu.Lock()
	h.session.serverAt += "-restart"
	h.session.promptError = &herdr.APIError{Code: "agent_prompt_stalled", Message: "prompt-wait failed"}
	startsBefore := len(h.session.agentStartNames)
	h.session.mu.Unlock()
	f.env = setEnv(f.env, "HERDR_PLUGIN_EVENT_JSON", fmt.Sprintf(`{"event":"pane.agent_status_changed","data":{"pane_id":%q,"agent_status":"working"}}`, f.project.LeadPaneID))
	if code, out := f.run(t, "", "up", "--all"); code != 0 {
		t.Fatalf("restore: %d %s", code, out)
	}
	h.session.mu.Lock()
	h.session.promptError = nil
	h.session.mu.Unlock()
	if code, out := f.run(t, "", "relaunch", "t1"); code != 0 {
		t.Fatalf("explicit relaunch: %d %s", code, out)
	}
	for i := 0; i < 3; i++ {
		if code, out := f.run(t, "", "_event", "herdr", "pane.closed"); code != 0 {
			t.Fatalf("late event: %d %s", code, out)
		}
	}
	if code, out := f.run(t, "", "up", "--all"); code != 0 {
		t.Fatalf("late restore: %d %s", code, out)
	}
	h.session.mu.Lock()
	starts := 0
	for _, name := range h.session.agentStartNames[startsBefore:] {
		if strings.HasPrefix(name, "posse-"+f.project.Name+"-t1-") {
			starts++
		}
	}
	h.session.mu.Unlock()
	if starts != 2 {
		t.Fatalf("pending generation re-triggered recovery after successful explicit relaunch: starts=%d, want one failed restore attempt plus one explicit launch", starts)
	}
}
