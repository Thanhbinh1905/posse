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
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/daemon"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

type modelLog struct {
	mu     sync.Mutex
	bodies []string
}

func (l *modelLog) add(body string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.bodies = append(l.bodies, body)
}

// copies is how many times marker reached the Lead: the most copies one
// model request carries, since each request repeats the whole conversation.
func (l *modelLog) copies(marker string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	most := 0
	for _, body := range l.bodies {
		most = max(most, strings.Count(body, marker))
	}
	return most
}

func (l *modelLog) last() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.bodies) == 0 {
		return ""
	}
	body := l.bodies[len(l.bodies)-1]
	var request struct {
		Messages []json.RawMessage `json:"messages"`
		Input    []json.RawMessage `json:"input"`
	}
	if json.Unmarshal([]byte(body), &request) == nil {
		if messages := append(request.Messages, request.Input...); len(messages) > 0 {
			body = string(messages[len(messages)-1])
		}
	}
	return body[max(0, len(body)-3000):]
}

func responsesModel(t *testing.T, log *modelLog) *httptest.Server {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		log.add(string(body))
		w.Header().Set("Content-Type", "text/event-stream")
		emit := func(typ string, value map[string]any) {
			value["type"] = typ
			encoded, _ := json.Marshal(value)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", typ, encoded)
		}
		emit("response.created", map[string]any{"response": map[string]any{"id": "response"}})
		emit("response.output_item.done", map[string]any{"output_index": 0, "item": map[string]any{"type": "message", "id": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "Noted."}}}})
		emit("response.completed", map[string]any{"response": map[string]any{"id": "response", "status": "completed", "output": []any{}, "usage": map[string]any{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2}}})
	}))
	t.Cleanup(server.Close)
	return server
}

type inboxLeadHarness struct {
	kind string
	// prepare writes the harness's isolated configuration, starts its fake
	// model and returns the environment and Lead arguments.
	prepare func(t *testing.T, root string, env []string, log *modelLog) ([]string, string)
}

var inboxLeadHarnesses = []inboxLeadHarness{
	{kind: "pi", prepare: func(t *testing.T, root string, env []string, log *modelLog) ([]string, string) {
		piHome := filepath.Join(root, "pi")
		if err := os.MkdirAll(piHome, 0o700); err != nil {
			t.Fatal(err)
		}
		model := responsesModel(t, log)
		models := fmt.Sprintf(`{"providers":{"local":{"baseUrl":%q,"api":"openai-responses","apiKey":"local-test-only","models":[{"id":"test","contextWindow":200000,"maxTokens":1024}]}}}`, model.URL)
		trust, _ := json.Marshal(map[string]bool{root: true})
		for name, data := range map[string]string{"models.json": models, "settings.json": `{"retry":{"enabled":false},"showImages":false}`, "trust.json": string(trust)} {
			if err := os.WriteFile(filepath.Join(piHome, name), []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return env, "args = [\"--provider\", \"local\", \"--model\", \"test\"]\n"
	}},
	{kind: "claude", prepare: func(t *testing.T, root string, env []string, log *modelLog) ([]string, string) {
		var calls int
		var mu sync.Mutex
		read := map[string]bool{}
		answered := 0
		// The model acts as a Lead: on each prompt it starts a background
		// `posse inbox --wait`, reads each output file Claude Code reports
		// done, starts the next wait and then ends the turn.
		model := claudeLocalModel(t, func(_ int, body string) []map[string]any {
			log.add(body)
			var request struct {
				Tools    []any `json:"tools"`
				Messages []struct {
					Content json.RawMessage `json:"content"`
				} `json:"messages"`
			}
			if json.Unmarshal([]byte(body), &request) != nil || len(request.Tools) == 0 || len(request.Messages) == 0 {
				return []map[string]any{{"type": "text", "text": "Noted."}}
			}
			mu.Lock()
			defer mu.Unlock()
			calls++
			id := fmt.Sprint(calls)
			for _, match := range outputFile.FindAllStringSubmatch(body, -1) {
				if !read[match[1]] {
					read[match[1]] = true
					return []map[string]any{{"type": "tool_use", "id": "read_" + id, "name": "Read", "input": map[string]string{"file_path": match[1]}}}
				}
			}
			previous := ""
			if len(request.Messages) > 1 {
				previous = string(request.Messages[len(request.Messages)-2].Content)
			}
			if prompts := strings.Count(body, `"Hello"`); prompts > answered {
				answered = prompts
			} else if strings.LastIndex(previous, `"id":"inbox_`) > strings.LastIndex(previous, `"id":"read_`) {
				return []map[string]any{{"type": "text", "text": "Waiting for Notices."}}
			}
			return []map[string]any{{"type": "tool_use", "id": "inbox_" + id, "name": "Bash", "input": map[string]any{"command": "posse inbox --wait", "run_in_background": true, "description": "Wait for Posse Notices"}}}
		})
		state, _ := json.Marshal(map[string]any{"hasCompletedOnboarding": true, "bypassPermissionsModeAccepted": true, "theme": "dark", "customApiKeyResponses": map[string]any{"approved": []string{"local-test-only"}}, "projects": map[string]any{filepath.Join(root, "repo"): map[string]any{"hasTrustDialogAccepted": true, "hasCompletedProjectOnboarding": true}}})
		if err := os.WriteFile(filepath.Join(root, "claude", ".claude.json"), state, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "claude", "settings.json"), []byte(`{"skipDangerousModePermissionPrompt":true}`), 0o600); err != nil {
			t.Fatal(err)
		}
		for key, value := range map[string]string{"ANTHROPIC_BASE_URL": model.URL, "ANTHROPIC_API_KEY": "local-test-only", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1"} {
			env = setEnv(env, key, value)
		}
		return env, "args = [\"--model\", \"claude-sonnet-4-6\"]\n"
	}},
	{kind: "codex", prepare: func(t *testing.T, root string, env []string, log *modelLog) ([]string, string) {
		model := responsesModel(t, log)
		config := fmt.Sprintf("model_provider=\"local\"\n[model_providers.local]\nname=\"local\"\nbase_url=%q\nwire_api=\"responses\"\nrequires_openai_auth=false\n[projects.%q]\ntrust_level=\"trusted\"\n", model.URL+"/v1", filepath.Join(root, "repo"))
		if err := os.WriteFile(filepath.Join(root, "codex", "config.toml"), []byte(config), 0o600); err != nil {
			t.Fatal(err)
		}
		return env, "args = [\"--sandbox\", \"danger-full-access\", \"-m\", \"gpt-test\"]\n"
	}},
	{kind: "opencode", prepare: func(t *testing.T, root string, env []string, log *modelLog) ([]string, string) {
		model := claudeLocalModel(t, func(_ int, body string) []map[string]any {
			log.add(body)
			return []map[string]any{{"type": "text", "text": "Noted."}}
		})
		config, _ := json.Marshal(map[string]any{"model": "local/test", "small_model": "local/test", "provider": map[string]any{"local": map[string]any{"npm": "@ai-sdk/anthropic", "options": map[string]string{"baseURL": model.URL + "/v1", "apiKey": "local-only"}, "models": map[string]any{"test": map[string]any{"name": "test", "limit": map[string]int{"context": 100000, "output": 1024}}}}}})
		for _, key := range []string{"XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME"} {
			env = setEnv(env, key, filepath.Join(root, key))
		}
		configDir := filepath.Join(root, "xdg", "opencode")
		for _, directory := range []string{configDir, filepath.Join(root, "home", ".config", "opencode")} {
			if err := os.MkdirAll(directory, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		install := exec.Command("npm", "install", "--prefix", configDir, "--ignore-scripts", "--no-audit", "--no-fund", "@opencode-ai/plugin@1.18.35")
		install.Env = setEnv(env, "npm_config_cache", filepath.Join(root, "npm-cache"))
		if output, err := install.CombinedOutput(); err != nil {
			t.Fatalf("OpenCode dependencies: %s: %v", output, err)
		}
		return setEnv(env, "OPENCODE_CONFIG_CONTENT", string(config)), "args = [\"--model\", \"local/test\"]\n"
	}},
}

var outputFile = regexp.MustCompile(`<output-file>([^<]+)</output-file>`)

func TestLeadInboxDeliversEachNoticeOnce(t *testing.T) {
	for _, harness := range inboxLeadHarnesses {
		t.Run(harness.kind, func(t *testing.T) {
			t.Parallel()
			testLeadInbox(t, harness)
		})
	}
}

func testLeadInbox(t *testing.T, harness inboxLeadHarness) {
	if _, err := exec.LookPath(harness.kind); err != nil {
		t.Skipf("real %s executable is not installed", harness.kind)
	}
	root := newFixtureRoot(t, fixturePrefix("inbox-"+harness.kind+"-"))
	binDir := filepath.Join(root, "bin")
	home := filepath.Join(root, "posse")
	for _, directory := range []string{binDir, home, filepath.Join(root, "home"), filepath.Join(root, "claude"), filepath.Join(root, "codex")} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	env := isolatedE2EEnv(t, root)
	binary := filepath.Join(binDir, "posse")
	build := exec.Command("go", "build", "-o", binary, "./cmd/posse")
	build.Dir, build.Env = moduleRoot(t), env
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build posse: %v\n%s", err, output)
	}
	env = setEnv(env, "POSSE_TEST_ROOT", root)
	env = setEnv(env, "PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	log := &modelLog{}
	env, profile := harness.prepare(t, root, env, log)
	config := fmt.Sprintf("delivery = \"local\"\n[lead]\nharness = %q\n[harness.%s]\n%s\n", harness.kind, harness.kind, profile)
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(root, "repo")
	initRepository(t, repo, filepath.Join(root, "origin.git"), env)
	if _, err := herdr.WriteIsolatedConfig(root); err != nil {
		t.Fatal(err)
	}
	client := herdr.NewWithEnv("herdr", env)
	startServer(t, client)
	runPosse(t, binary, root, env, "update", "--integrations", "--binary", binary)
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var project store.Project
	turnEnds := func() int {
		var count int
		_ = db.QueryRow(`SELECT count(*) FROM events WHERE project_id=? AND task_id IS NULL AND kind='turn_end'`, project.ID).Scan(&count)
		return count
	}
	startLead := func() {
		t.Helper()
		workspace, err := createWorkspace(client, repo)
		if err != nil {
			t.Fatal(err)
		}
		previous := project.LeadPaneID
		if _, err := client.Run(context.Background(), "pane", "run", workspace.RootPane.PaneID, "posse up --name shop --yes"); err != nil {
			t.Fatal(err)
		}
		if !waitForCondition(90*time.Second, func() bool {
			project, err = db.ProjectByName(context.Background(), "shop")
			return err == nil && project.LeadPaneID != "" && project.LeadPaneID != previous
		}) {
			screen, _ := client.Run(context.Background(), "pane", "read", workspace.RootPane.PaneID)
			t.Fatalf("posse up did not start the %s Lead:\n%s", harness.kind, screen)
		}
		time.Sleep(8 * time.Second)
		if _, err := client.Run(context.Background(), "pane", "run", project.LeadPaneID, "Hello"); err != nil {
			t.Fatal(err)
		}
		if !waitForCondition(60*time.Second, func() bool {
			var events int
			_ = db.QueryRow(`SELECT count(*) FROM events WHERE pane_id=? AND kind='turn_end'`, project.LeadPaneID).Scan(&events)
			return events > 0
		}) {
			screen, _ := client.Run(context.Background(), "pane", "read", project.LeadPaneID)
			t.Fatalf("the %s Lead did not finish its first turn:\n%s", harness.kind, screen)
		}
	}
	deliver := func(marker string) {
		t.Helper()
		if !waitForCondition(90*time.Second, func() bool {
			notices, err := db.Notices(context.Background(), project.ID, true)
			return err == nil && len(notices) == 0 && log.copies(marker) > 0
		}) {
			screen, _ := client.Run(context.Background(), "pane", "read", project.LeadPaneID)
			notices, _ := db.Notices(context.Background(), project.ID, false)
			t.Fatalf("the %s Lead did not receive and finish %s: copies=%d notices=%+v\n%s\nlast model request: %s", harness.kind, marker, log.copies(marker), notices, screen, log.last())
		}
		ends := turnEnds()
		time.Sleep(6 * time.Second)
		if copies := log.copies(marker); copies != 1 {
			t.Fatalf("the %s Lead received %s %d times, want once", harness.kind, marker, copies)
		}
		t.Logf("%s: received once, then %d more Lead turns in 6s", marker, turnEnds()-ends)
	}
	raise := func(marker string) {
		t.Helper()
		if _, err := db.CreateNotice(context.Background(), store.Notice{ProjectID: project.ID, Kind: "task_done", Summary: marker}); err != nil {
			t.Fatal(err)
		}
	}

	startLead()
	raise("idle-marker")
	deliver("idle-marker")

	pid := daemon.Running(home)
	if pid == 0 {
		t.Fatal("posse up did not start the daemon")
	}
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if !waitForCondition(10*time.Second, func() bool { return daemon.Running(home) == 0 }) {
		t.Fatal("the daemon did not stop")
	}
	raise("daemon-restart-marker")
	time.Sleep(3 * time.Second)
	env = setEnv(env, "POSSE_HOME", home)
	startFixtureDaemon(t, binary, repo, env)
	deliver("daemon-restart-marker")

	if _, err := client.Run(context.Background(), "pane", "close", project.LeadPaneID); err != nil {
		t.Fatal(err)
	}
	raise("lead-restart-marker")
	startLead()
	deliver("lead-restart-marker")
	if copies := log.copies("idle-marker") + log.copies("daemon-restart-marker"); copies != 2 {
		t.Fatalf("Notices seen before the Lead restart reached the Lead %d times in total, want 2", copies)
	}
	if harness.kind == "pi" {
		resumePiLeadAfterUpgrade(t, client, root, env, home, project, log, raise)
	}
}

// staleReceiver is a Notice receiver an older posse wrote: it runs a command
// the current binary removed, so it never delivers.
const staleReceiver = `// @ts-nocheck
import { spawn } from "node:child_process";
export default function (pi) {
	pi.on("session_start", () => {
		const child = spawn("posse", ["watch", "--quiet-routine", "--handoff", "--destination", "pi:stale", "--continue-fresh"], { stdio: ["ignore", "pipe", "ignore"] });
		child.stdout.on("data", (chunk) => pi.sendMessage({ customType: "posse-notices", content: String(chunk), display: true }, { triggerTurn: true, deliverAs: "followUp" }));
	});
}
`

// resumePiLeadAfterUpgrade leaves a receiver of an older posse on disk, as a
// replaced binary does, then resumes the Lead as a bare pi in its pane, which
// loads only the copy `posse update --integrations` installed. A `pi -p` child that inherits
// the Lead pane must not activate that copy.
func resumePiLeadAfterUpgrade(t *testing.T, client *herdr.Client, root string, env []string, home string, project store.Project, log *modelLog, raise func(string)) {
	t.Helper()
	receiver := filepath.Join(home, "lead-pi-receiver.ts")
	if err := os.WriteFile(receiver, []byte(staleReceiver), 0o600); err != nil {
		t.Fatal(err)
	}
	probe := exec.Command("pi", "-p", "probe", "--provider", "local", "--model", "test")
	probe.Dir, probe.Env = filepath.Join(root, "repo"), setEnv(env, "HERDR_PANE_ID", project.LeadPaneID)
	if output, err := probe.CombinedOutput(); err != nil {
		t.Fatalf("pi -p in the Lead pane environment: %v\n%s", err, output)
	}
	if contents, err := os.ReadFile(receiver); err != nil || string(contents) != staleReceiver {
		t.Fatalf("a pi -p child of the Lead pane activated the global Lead extension: err=%v", err)
	}
	if _, err := client.Run(context.Background(), "pane", "run", project.LeadPaneID, "/quit"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * time.Second)
	if _, err := client.Run(context.Background(), "pane", "run", project.LeadPaneID, "pi --provider local --model test"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(8 * time.Second)
	raise("resumed-marker")
	// A bare pi has no Posse events extension, so no turn marks the batch
	// seen; the test checks that the receiver delivered it.
	if !waitForCondition(90*time.Second, func() bool { return log.copies("resumed-marker") > 0 }) {
		screen, _ := client.Run(context.Background(), "pane", "read", project.LeadPaneID)
		t.Fatalf("the resumed pi Lead did not receive resumed-marker:\n%s\nlast model request: %s", screen, log.last())
	}
}
