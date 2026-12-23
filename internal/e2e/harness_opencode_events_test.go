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

func TestLiveOpenCodeHarnessEvents(t *testing.T) {
	executable, err := exec.LookPath("opencode")
	if err != nil {
		t.Skip("OpenCode not installed")
	}
	root := newFixtureRoot(t, "posse-e2e-opencode-events-")
	env := isolatedE2EEnv(t, root)
	for _, key := range []string{"XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME"} {
		env = setEnv(env, key, filepath.Join(root, key))
	}
	version := exec.Command(executable, "--version")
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
			return []map[string]any{{"type": "tool_use", "id": "read_skill", "name": "read", "input": map[string]string{"filePath": skillPath}}}
		case strings.Contains(body, `"tool_use_id":"read_skill"`) && !strings.Contains(body, `"tool_use_id":"permission_probe"`):
			return []map[string]any{{"type": "tool_use", "id": "permission_probe", "name": "bash", "input": map[string]string{"command": "touch " + shellQuote(filepath.Join(root, "approval-proof")), "description": "Create the event approval proof"}}}
		}
		return []map[string]any{{"type": "text", "text": "Hook proof complete."}}
	})
	hooks := filepath.Join(root, "hooks")
	args, err := harness.Install(hooks, binary, "opencode", nil)
	if err != nil {
		t.Fatal(err)
	}
	config, _ := json.Marshal(map[string]any{"plugin": []string{"file://" + filepath.Join(hooks, "events.js")}, "model": "events/test", "small_model": "events/test", "permission": map[string]string{"read": "allow", "bash": "ask"}, "provider": map[string]any{"events": map[string]any{"npm": "@ai-sdk/anthropic", "options": map[string]string{"baseURL": api.URL + "/v1", "apiKey": "local-only"}, "models": map[string]any{"test": map[string]any{"name": "test", "limit": map[string]int{"context": 100000, "output": 1024}}}}}})
	env = setEnv(env, "OPENCODE_CONFIG_CONTENT", string(config))
	configDir := filepath.Join(root, "xdg", "opencode")
	if err := os.MkdirAll(configDir, 0700); err != nil {
		t.Fatal(err)
	}
	install := exec.Command("npm", "install", "--prefix", configDir, "--ignore-scripts", "--no-audit", "--no-fund", "@opencode-ai/plugin@1.18.35")
	install.Env = setEnv(env, "npm_config_cache", filepath.Join(root, "npm-cache"))
	if output, err := install.CombinedOutput(); err != nil {
		t.Fatalf("OpenCode dependencies: %s: %v", output, err)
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
	command := shellQuote(executable) + " --print-logs --log-level DEBUG 2>" + shellQuote(filepath.Join(root, "opencode.log"))
	for _, arg := range args {
		command += " " + shellQuote(arg)
	}
	run(command)
	waitForHarnessReady(t, client, pane, "Ask anything", 45*time.Second)
	run("Read the example skill and create the event proof.")
	waitKind := func(kind string) {
		t.Helper()
		if !waitForCondition(45*time.Second, func() bool {
			var n int
			return db.QueryRow(`SELECT count(*) FROM events WHERE source='opencode' AND kind=?`, kind).Scan(&n) == nil && n > 0
		}) {
			screen, _ := client.Call(context.Background(), "pane.read", map[string]any{"pane_id": pane, "source": "visible"})
			log, _ := os.ReadFile(filepath.Join(root, "opencode.log"))
			if len(log) > 12000 {
				log = log[len(log)-12000:]
			}
			t.Fatalf("missing %s event: %s\n%s", kind, screen, log)
		}
		t.Logf("observed opencode %s", kind)
	}
	waitKind("turn_start")
	waitKind("skill")
	waitKind("approval_wait")
	if _, err := client.Run(context.Background(), "pane", "send-keys", pane, "enter"); err != nil {
		t.Fatal(err)
	}
	waitKind("turn_end")
	time.Sleep(300 * time.Millisecond)
	if _, err := client.Run(context.Background(), "pane", "send-keys", pane, "ctrl+d"); err != nil {
		t.Fatal(err)
	}
	waitKind("exit")
}
