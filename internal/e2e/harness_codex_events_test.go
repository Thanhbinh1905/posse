//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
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

func TestLiveCodexHarnessEvents(t *testing.T) {
	executable, err := exec.LookPath("codex")
	if err != nil {
		t.Skip("Codex not installed")
	}
	root := newFixtureRoot(t, "posse-e2e-codex-events-")
	env := isolatedE2EEnv(t, root)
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
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		emit := func(typ string, value map[string]any) {
			value["type"] = typ
			data, _ := json.Marshal(value)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", typ, data)
		}
		emit("response.created", map[string]any{"response": map[string]string{"id": "proof"}})
		item := map[string]any{"type": "message", "id": "message", "role": "assistant", "content": []any{map[string]string{"type": "output_text", "text": "Hook proof complete."}}}
		command, call := "", ""
		if !strings.Contains(string(data), `"call_id":"read_skill"`) {
			command, call = "cat "+shellQuote(skillPath), "read_skill"
		} else if !strings.Contains(string(data), `"call_id":"permission_probe"`) {
			command, call = "touch "+shellQuote(filepath.Join(root, "approval-proof")), "permission_probe"
		}
		if command != "" {
			input := map[string]any{"cmd": command, "login": false, "yield_time_ms": 1000}
			if call == "permission_probe" {
				input["sandbox_permissions"] = "require_escalated"
				input["justification"] = "Allow the event approval proof?"
			}
			args, _ := json.Marshal(input)
			item = map[string]any{"type": "function_call", "id": call, "call_id": call, "name": "exec_command", "arguments": string(args)}
		}
		emit("response.output_item.done", map[string]any{"output_index": 0, "item": item})
		emit("response.completed", map[string]any{"response": map[string]any{"id": "proof", "status": "completed", "output": []any{}, "usage": map[string]int{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2}}})
	}))
	defer api.Close()
	home := filepath.Join(root, "codex")
	if err := os.MkdirAll(home, 0700); err != nil {
		t.Fatal(err)
	}
	config := fmt.Sprintf("model_provider=\"events\"\n[model_providers.events]\nname=\"local\"\nbase_url=%q\nwire_api=\"responses\"\nrequires_openai_auth=false\n[projects.%q]\ntrust_level=\"trusted\"\n", api.URL+"/v1", root)
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	args, err := harness.Install(filepath.Join(root, "hooks"), binary, "codex", []string{"--model", "gpt-6-astra", "--sandbox", "read-only", "--ask-for-approval", "on-request", "--no-alt-screen"})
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
	command := shellQuote(executable)
	for _, arg := range args {
		command += " " + shellQuote(arg)
	}
	run(command)
	time.Sleep(4 * time.Second)
	run("Read the example skill and create the event proof.")
	waitKind := func(kind string) {
		t.Helper()
		if !waitForCondition(40*time.Second, func() bool {
			var n int
			return db.QueryRow(`SELECT count(*) FROM events WHERE source='codex' AND kind=?`, kind).Scan(&n) == nil && n > 0
		}) {
			screen, _ := client.Call(context.Background(), "pane.read", map[string]any{"pane_id": pane, "source": "visible"})
			t.Fatalf("missing %s event: %s", kind, screen)
		}
		t.Logf("observed codex %s", kind)
	}
	waitKind("turn_start")
	waitKind("skill")
	waitKind("approval_wait")
	time.Sleep(time.Second)
	if _, err := client.Run(context.Background(), "pane", "send-keys", pane, "enter"); err != nil {
		t.Fatal(err)
	}
	waitKind("turn_end")
	run("/quit")
	waitKind("exit")
}
