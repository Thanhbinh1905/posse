//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/harness"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

func TestLivePiHarnessEvents(t *testing.T) {
	pi, err := exec.LookPath("pi")
	if err != nil {
		t.Skip("Pi not installed")
	}
	if path := os.Getenv("POSSE_LIVE_PI_BINARY"); path != "" {
		pi = path
	}
	root := newFixtureRoot(t, "posse-e2e-events-")
	env := isolatedE2EEnv(t, root)
	version := exec.Command(pi, "--version")
	version.Env = env
	output, err := version.CombinedOutput()
	if err != nil {
		t.Fatalf("Pi version: %s: %v", output, err)
	}
	t.Logf("Pi %s", strings.TrimSpace(string(output)))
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
	var requests atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		var delta any = map[string]any{"content": "Observed skill."}
		finish := "stop"
		if requests.Add(1) == 1 {
			args, _ := json.Marshal(map[string]string{"path": skillPath})
			delta = map[string]any{"tool_calls": []any{map[string]any{"index": 0, "id": "read-skill", "type": "function", "function": map[string]string{"name": "read", "arguments": string(args)}}}}
			finish = "tool_calls"
		}
		data, _ := json.Marshal(map[string]any{"id": "event-proof", "object": "chat.completion.chunk", "model": "test", "choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": nil}}})
		fmt.Fprintf(w, "data: %s\n\ndata: {\"id\":\"event-proof\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":%q}]}\n\ndata: [DONE]\n\n", data, finish)
	}))
	defer api.Close()
	home := filepath.Join(root, "pi")
	if err := os.MkdirAll(home, 0700); err != nil {
		t.Fatal(err)
	}
	models := fmt.Sprintf(`{"providers":{"events":{"baseUrl":%q,"api":"openai-completions","apiKey":"local-only","models":[{"id":"test","contextWindow":100000,"maxTokens":1024}]}}}`, api.URL+"/v1")
	for name, content := range map[string]string{"models.json": models, "settings.json": `{"defaultProjectTrust":"yes","retry":{"enabled":false}}`} {
		if err := os.WriteFile(filepath.Join(home, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	prompt := filepath.Join(root, "prompt.ts")
	if err := os.WriteFile(prompt, []byte(`export default function(pi) { pi.registerCommand("proof-approval", {handler: async (_,ctx) => { await ctx.ui.confirm("Event proof", "Continue?"); }}); }`), 0600); err != nil {
		t.Fatal(err)
	}
	args, err := harness.Install(filepath.Join(root, "hooks"), binary, "pi", []string{"--provider", "events", "--model", "test", "--no-skills", "--no-prompt-templates", "--extension", prompt})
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
	command := shellQuote(pi)
	for _, arg := range args {
		command += " " + shellQuote(arg)
	}
	call := func(method string, params map[string]any) {
		t.Helper()
		if method == "pane.run" {
			_, err := client.Run(context.Background(), "pane", "run", pane, params["command"].(string))
			if err != nil {
				t.Fatal(err)
			}
			return
		}
		if _, err := client.Call(context.Background(), method, params); err != nil {
			t.Fatal(err)
		}
	}
	call("pane.run", map[string]any{"pane_id": pane, "command": command})
	time.Sleep(4 * time.Second)
	call("pane.run", map[string]any{"pane_id": pane, "command": "Read the example skill and say hello."})
	waitKind := func(kind string) {
		t.Helper()
		if !waitForCondition(30*time.Second, func() bool {
			var n int
			return db.QueryRow(`SELECT count(*) FROM events WHERE source='pi' AND kind=?`, kind).Scan(&n) == nil && n > 0
		}) {
			screen, _ := client.Call(context.Background(), "pane.read", map[string]any{"pane_id": pane, "source": "visible"})
			t.Fatalf("missing %s event: %s", kind, screen)
		}
		t.Logf("observed pi %s", kind)
	}
	waitKind("turn_start")
	waitKind("skill")
	waitKind("turn_end")
	call("pane.run", map[string]any{"pane_id": pane, "command": "/proof-approval"})
	waitKind("approval_wait")
	call("pane.send_keys", map[string]any{"pane_id": pane, "keys": []string{"esc"}})
	call("pane.run", map[string]any{"pane_id": pane, "command": "/quit"})
	waitKind("exit")
}
