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
	"sync/atomic"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/harness"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

const silentReply = "The work is not finished."

// A real Claude or Pi Worker that ends its turn without a Signal gets one
// continue message from Posse in its pane; when it stops silently again, the
// Lead gets exactly one task_stuck Notice.
func TestLiveSilentTurnEndNudge(t *testing.T) {
	for _, source := range []string{"claude", "pi"} {
		t.Run(source, func(t *testing.T) {
			binary, err := exec.LookPath(source)
			if err != nil {
				t.Skip(source + " not installed")
			}
			f := newContractFixture(t, "local")
			for _, setting := range [][2]string{{"defaults.stall_after", "1h"}, {"defaults.idle_after", "2s"}} {
				f.ok(t, f.repo, f.env, "config", "set", setting[0], setting[1])
			}
			task := f.start(t, "t1", "change", "")
			worker := f.workerEnv(t, task)
			var nudged atomic.Int32
			seen := func(body string) {
				if strings.Contains(body, "without a done, ask or fail Signal") {
					nudged.Add(1)
				}
			}
			env := []string{"POSSE_HOME=" + envValue(worker, "POSSE_HOME"), "POSSE_PROJECT=" + envValue(worker, "POSSE_PROJECT"), "POSSE_TASK=" + envValue(worker, "POSSE_TASK")}
			var args []string
			switch source {
			case "claude":
				api := claudeLocalModel(t, func(_ int, body string) []map[string]any {
					seen(body)
					return []map[string]any{{"type": "text", "text": silentReply}}
				})
				home := filepath.Join(f.root, "real-claude")
				if err := os.MkdirAll(home, 0700); err != nil {
					t.Fatal(err)
				}
				state, _ := json.Marshal(map[string]any{"hasCompletedOnboarding": true, "theme": "dark", "customApiKeyResponses": map[string]any{"approved": []string{"local-test-only"}}, "projects": map[string]any{task.Worktree: map[string]any{"hasTrustDialogAccepted": true, "hasCompletedProjectOnboarding": true}}})
				contractWrite(t, filepath.Join(home, ".claude.json"), string(state), 0600)
				env = append(env, "CLAUDE_CONFIG_DIR="+home, "ANTHROPIC_BASE_URL="+api.URL, "ANTHROPIC_API_KEY=local-test-only", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1")
				args, err = harness.Install(filepath.Join(f.root, "hooks"), f.binary, "claude", []string{"--model", "claude-opus-4-6", "--permission-mode", "default", "--setting-sources", ""})
			case "pi":
				api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					body, _ := io.ReadAll(r.Body)
					seen(string(body))
					w.Header().Set("Content-Type", "text/event-stream")
					chunk, _ := json.Marshal(map[string]any{"id": "nudge", "object": "chat.completion.chunk", "model": "test", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": silentReply}, "finish_reason": nil}}})
					fmt.Fprintf(w, "data: %s\n\ndata: {\"id\":\"nudge\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", chunk)
				}))
				t.Cleanup(api.Close)
				home := filepath.Join(f.root, "real-pi")
				if err := os.MkdirAll(home, 0700); err != nil {
					t.Fatal(err)
				}
				models := fmt.Sprintf(`{"providers":{"nudge":{"baseUrl":%q,"api":"openai-completions","apiKey":"local-only","models":[{"id":"test","contextWindow":100000,"maxTokens":1024}]}}}`, api.URL+"/v1")
				contractWrite(t, filepath.Join(home, "models.json"), models, 0600)
				contractWrite(t, filepath.Join(home, "settings.json"), `{"defaultProjectTrust":"yes","retry":{"enabled":false}}`, 0600)
				env = append(env, "PI_CODING_AGENT_DIR="+home)
				args, err = harness.Install(filepath.Join(f.root, "hooks"), f.binary, "pi", []string{"--provider", "nudge", "--model", "test", "--no-skills", "--no-prompt-templates"})
			}
			if err != nil {
				t.Fatal(err)
			}
			client := herdr.NewWithEnv("herdr", f.env)
			workspace, err := createWorkspace(client, task.Worktree)
			if err != nil {
				t.Fatal(err)
			}
			pane := workspace.RootPane.PaneID
			command := "env"
			for _, entry := range env {
				command += " " + shellQuote(entry)
			}
			command += " " + shellQuote(binary)
			for _, arg := range args {
				command += " " + shellQuote(arg)
			}
			run := func(text string) {
				t.Helper()
				if _, err := client.Run(context.Background(), "pane", "run", pane, text); err != nil {
					t.Fatal(err)
				}
			}
			run(command)
			time.Sleep(5 * time.Second)
			run("Do the Task.")

			db, err := store.Open(f.home)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			events := func(kind string) int {
				var n int
				_ = db.QueryRow(`SELECT COUNT(*) FROM events e JOIN tasks t ON t.id=e.task_id WHERE t.seq=1 AND e.source=? AND e.kind=?`, source, kind).Scan(&n)
				return n
			}
			screen := func() string {
				raw, _ := client.Call(context.Background(), "pane.read", map[string]any{"pane_id": pane, "source": "visible"})
				return string(raw)
			}
			if !waitForCondition(60*time.Second, func() bool { return events("nudge") == 1 && events("turn_end") == 1 }) {
				t.Fatalf("want one nudge and one turn_end, got %d and %d; model saw the nudge %d times\n%s", events("nudge"), events("turn_end"), nudged.Load(), screen())
			}
			if nudged.Load() == 0 {
				t.Fatalf("the model never received the nudge\n%s", screen())
			}
			t.Logf("%s pane after the nudge:\n%s", source, screen())

			stuck := func() (int, string) {
				var n int
				var summary string
				_ = db.QueryRow(`SELECT COUNT(*), COALESCE(MAX(summary),'') FROM notices n JOIN tasks t ON t.id=n.task_id WHERE t.seq=1 AND n.kind='task_stuck' AND json_extract(n.data_json,'$.posture')='idle_without_report'`).Scan(&n, &summary)
				return n, summary
			}
			time.Sleep(3 * time.Second)
			if !waitForWatchPasses(t, f.binary, f.repo, f.leadEnv, 10, func() bool { n, _ := stuck(); return n >= 1 }) {
				t.Fatalf("no task_stuck Notice after the second silent turn end\n%s", screen())
			}
			for range 3 {
				runWatchPass(t, f.binary, f.repo, f.leadEnv)
			}
			n, summary := stuck()
			if n != 1 || events("nudge") != 1 {
				t.Fatalf("want one task_stuck and one nudge, got %d and %d", n, events("nudge"))
			}
			t.Logf("Lead Notice: task_stuck %q", summary)
		})
	}
}
