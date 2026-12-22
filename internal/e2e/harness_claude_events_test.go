//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/harness"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

func TestLiveClaudeHarnessEvents(t *testing.T) {
	claude, err := exec.LookPath("claude")
	if err != nil {
		t.Skip("Claude not installed")
	}
	root := newFixtureRoot(t, "posse-e2e-claude-events-")
	env := isolatedE2EEnv(t, root)
	version := exec.Command(claude, "--version")
	version.Env = env
	output, err := version.CombinedOutput()
	if err != nil {
		t.Fatal(err)
	}
	t.Log(strings.TrimSpace(string(output)))
	binary := filepath.Join(root, "posse-bin")
	build := exec.Command("go", "build", "-o", binary, "./cmd/posse")
	build.Dir = moduleRoot(t)
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %s: %v", output, err)
	}
	db, err := store.Open(filepath.Join(root, "posse"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	skillPath := filepath.Join(root, "example", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(skillPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(skillPath, []byte("# Example\nSay hello.\n"), 0600); err != nil {
		t.Fatal(err)
	}
	api := claudeLocalModel(t, func(_ int, body string) []map[string]any {
		switch {
		case strings.Contains(body, "Read the example skill and create the event proof.") && !strings.Contains(body, `"tool_use_id":"read_skill"`):
			return []map[string]any{{"type": "tool_use", "id": "read_skill", "name": "Read", "input": map[string]string{"file_path": skillPath}}}
		case strings.Contains(body, `"tool_use_id":"read_skill"`) && !strings.Contains(body, `"tool_use_id":"permission_probe"`):
			return []map[string]any{{"type": "tool_use", "id": "permission_probe", "name": "Bash", "input": map[string]string{"command": "touch " + shellQuote(filepath.Join(root, "approval-proof")), "description": "Create the event approval proof"}}}
		}
		return []map[string]any{{"type": "text", "text": "Hook proof complete."}}
	})
	for key, value := range map[string]string{"ANTHROPIC_BASE_URL": api.URL, "ANTHROPIC_API_KEY": "local-test-only", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1"} {
		env = setEnv(env, key, value)
	}
	home := filepath.Join(root, "claude")
	if err := os.MkdirAll(home, 0700); err != nil {
		t.Fatal(err)
	}
	state, _ := json.Marshal(map[string]any{"hasCompletedOnboarding": true, "theme": "dark", "customApiKeyResponses": map[string]any{"approved": []string{"local-test-only"}}, "projects": map[string]any{root: map[string]any{"hasTrustDialogAccepted": true, "hasCompletedProjectOnboarding": true}}})
	if err := os.WriteFile(filepath.Join(home, ".claude.json"), state, 0600); err != nil {
		t.Fatal(err)
	}
	args, err := harness.Install(filepath.Join(root, "hooks"), binary, "claude", []string{"--model", "claude-opus-4-6", "--permission-mode", "default", "--setting-sources", ""})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := herdr.WriteIsolatedConfig(root); err != nil {
		t.Fatal(err)
	}
	client := &herdr.Client{Binary: "herdr", Env: append([]string(nil), env...)}
	startServer(t, client)
	workspace, err := createWorkspace(client, root)
	if err != nil {
		t.Fatal(err)
	}
	pane := workspace.RootPane.PaneID
	run := func(command string) {
		t.Helper()
		if _, err := client.Run(context.Background(), "pane", "run", pane, command); err != nil {
			t.Fatal(err)
		}
	}
	command := shellQuote(claude)
	for _, arg := range args {
		command += " " + shellQuote(arg)
	}
	run(command)
	time.Sleep(4 * time.Second)
	run("Read the example skill and create the event proof.")
	waitKind := func(kind string) {
		t.Helper()
		if !waitForCondition(30*time.Second, func() bool {
			var n int
			return db.QueryRow(`SELECT count(*) FROM events WHERE source='claude' AND kind=?`, kind).Scan(&n) == nil && n > 0
		}) {
			screen, _ := client.Call(context.Background(), "pane.read", map[string]any{"pane_id": pane, "source": "visible"})
			t.Fatalf("missing %s event: %s", kind, screen)
		}
		t.Logf("observed claude %s", kind)
	}
	waitKind("turn_start")
	waitKind("skill")
	waitKind("approval_wait")
	if _, err := client.Run(context.Background(), "pane", "send-keys", pane, "enter"); err != nil {
		t.Fatal(err)
	}
	waitKind("turn_end")
	run("/exit")
	waitKind("exit")
	var count int
	_ = db.QueryRow(`SELECT count(*) FROM events`).Scan(&count)
	t.Logf("%d native hook rows", count)
}
