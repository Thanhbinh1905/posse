//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

// researchE2EEnv puts the fake Codex and Pi harnesses on the Lead's PATH.
func researchE2EEnv(t *testing.T, f *prLifecycleFixture) []string {
	t.Helper()
	bin := filepath.Join(moduleRoot(t), "internal", "app", "testdata", "research")
	env := setEnv(f.leadEnv, "PATH", bin+string(os.PathListSeparator)+envValue(f.leadEnv, "PATH"))
	env = setEnv(env, "FAKE_RESEARCH_LOG", filepath.Join(f.root, "research-harness.log"))
	return setEnv(env, "CODEX_HOME", filepath.Join(f.root, "codex-research-home"))
}

func TestResidentPiResearchAdapterRemainsCompatibleAfterUpdate(t *testing.T) {
	f := newPRLifecycleFixtureWithLead(t, false)
	defer f.db.Close()
	stopLiveWatchRuntime(t, f.root)
	client := herdr.NewWithEnv("herdr", f.env)
	if _, err := client.Run(context.Background(), "pane", "release-agent", f.project.LeadPaneID, "--source", "posse.fake", "--agent", "claude"); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Run(context.Background(), "pane", "report-agent", f.project.LeadPaneID, "--source", "posse.fake", "--agent", "pi", "--state", "working"); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Run(context.Background(), "pane", "report-agent-session", f.project.LeadPaneID, "--source", "posse.fake", "--agent", "pi", "--agent-session-id", "retained-research-session", "--session-start-source", "startup"); err != nil {
		t.Fatal(err)
	}
	if err := f.db.SetProjectLeadAgent(context.Background(), f.project.ID, store.LeadAgent{Kind: "pi", Session: "retained-research-session"}); err != nil {
		t.Fatal(err)
	}
	env := researchE2EEnv(t, f)
	untrusted := exec.Command(f.binary, "_adapter", "research", "start", "--harness", "pi", "--scope", f.repo, "--prompt", "untrusted caller")
	untrusted.Dir, untrusted.Env = f.repo, env
	if output, err := untrusted.CombinedOutput(); err == nil || !strings.Contains(string(output), "legacy_adapter_forbidden") {
		t.Fatalf("unmarked caller used legacy research route: err=%v output=%s", err, output)
	}
	env = setEnv(env, "PI_CODING_AGENT", "1")
	env = setEnv(env, "PI_SESSION_ID", "retained-research-session")
	start := exec.Command(f.binary, "_adapter", "research", "start", "--harness", "pi", "--scope", f.repo, "--prompt", "resident adapter compatibility")
	start.Dir, start.Env = f.repo, env
	output, err := start.CombinedOutput()
	if err != nil {
		t.Fatalf("resident Pi research start: %v\n%s", err, output)
	}
	var started struct {
		Research struct {
			ID string `json:"id"`
		} `json:"research"`
	}
	if err := json.Unmarshal(output, &started); err != nil || started.Research.ID == "" {
		t.Fatalf("decode resident research start %q: %v", output, err)
	}
	wait := exec.Command(f.binary, "_adapter", "research", "wait", started.Research.ID)
	wait.Dir, wait.Env = f.repo, env
	output, err = wait.CombinedOutput()
	if err != nil {
		t.Fatalf("resident Pi research wait: %v\n%s", err, output)
	}
	var settled struct {
		Research struct {
			State      string `json:"state"`
			ResultText string `json:"result_text"`
		} `json:"research"`
	}
	if err := json.Unmarshal(output, &settled); err != nil || settled.Research.State != "completed" || settled.Research.ResultText != "pi answer to: resident adapter compatibility" {
		t.Fatalf("decode resident research result %q: %v", output, err)
	}
	env = setEnv(env, "FAKE_PI_MODE", "sleep")
	start = exec.Command(f.binary, "_adapter", "research", "start", "--harness", "pi", "--scope", f.repo, "--prompt", "resident adapter cancellation")
	start.Dir, start.Env = f.repo, env
	output, err = start.CombinedOutput()
	if err != nil {
		t.Fatalf("resident Pi research start for cancellation: %v\n%s", err, output)
	}
	started = struct {
		Research struct {
			ID string `json:"id"`
		} `json:"research"`
	}{}
	if err := json.Unmarshal(output, &started); err != nil || started.Research.ID == "" {
		t.Fatalf("decode resident cancellation start %q: %v", output, err)
	}
	cancel := exec.Command(f.binary, "_adapter", "research", "cancel", started.Research.ID)
	cancel.Dir, cancel.Env = f.repo, env
	output, err = cancel.CombinedOutput()
	if err != nil {
		t.Fatalf("resident Pi research cancel: %v\n%s", err, output)
	}
	var cancelled struct {
		Research struct {
			State string `json:"state"`
		} `json:"research"`
	}
	if err := json.Unmarshal(output, &cancelled); err != nil || cancelled.Research.State != "cancelled" {
		t.Fatalf("decode resident research cancellation %q: %v", output, err)
	}
}

func TestResearchHookRefusesWriteCapableClaudeChildren(t *testing.T) {
	f := newPRLifecycleFixtureWithLead(t, true)
	defer f.db.Close()
	hook := func(event map[string]any) (int, string) {
		event["session_id"], event["cwd"] = "parent-session", f.repo
		data, _ := json.Marshal(event)
		command := exec.Command(f.binary, "_research-hook", "claude", "--version", "2.1.308")
		command.Dir, command.Env, command.Stdin = f.repo, f.leadEnv, bytes.NewReader(data)
		var stderr bytes.Buffer
		command.Stderr = &stderr
		err := command.Run()
		code := 0
		if exit, ok := err.(*exec.ExitError); ok {
			code = exit.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		return code, stderr.String()
	}
	agent := func(id, agentType string) map[string]any {
		return map[string]any{"hook_event_name": "PreToolUse", "tool_name": "Agent", "tool_use_id": id, "tool_input": map[string]any{"subagent_type": agentType, "prompt": "look"}}
	}
	if code, stderr := hook(agent("t1", "general-purpose")); code != 2 || !strings.Contains(stderr, "refused") {
		t.Fatalf("general-purpose: %d %s", code, stderr)
	}
	if code, stderr := hook(agent("t2", "Explore")); code != 0 {
		t.Fatalf("Explore: %d %s", code, stderr)
	}
	if code, stderr := hook(map[string]any{"hook_event_name": "SubagentStart", "agent_id": "a1", "agent_type": "Explore"}); code != 0 {
		t.Fatalf("start: %d %s", code, stderr)
	}
	for tool, input := range map[string]map[string]any{"Write": {"file_path": "x"}, "Bash": {"command": "touch x"}} {
		if code, stderr := hook(map[string]any{"hook_event_name": "PreToolUse", "agent_id": "a1", "agent_type": "Explore", "permission_mode": "bypassPermissions", "tool_name": tool, "tool_input": input}); code != 2 {
			t.Fatalf("%s in child: %d %s", tool, code, stderr)
		}
	}
	if code, stderr := hook(map[string]any{"hook_event_name": "PreToolUse", "agent_id": "a1", "agent_type": "Explore", "tool_name": "Read", "tool_input": map[string]any{"file_path": "README.md"}}); code != 0 {
		t.Fatalf("Read in child: %d %s", code, stderr)
	}
	if _, err := os.Stat(filepath.Join(f.repo, "x")); !os.IsNotExist(err) {
		t.Fatalf("refused write left an effect: %v", err)
	}
	attempts, err := f.db.ResearchAttempts(context.Background(), store.ResearchAttemptFilter{ProjectID: f.project.ID})
	if err != nil || len(attempts) != 2 || attempts[0].State != "running" || attempts[0].ChildID != "a1" || attempts[1].State != "refused" {
		t.Fatalf("attempts=%+v err=%v", attempts, err)
	}
}
