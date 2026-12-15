//go:build e2e

package e2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/execgroup"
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

func realClaudeEnv(f *prLifecycleFixture, server string) []string {
	env := make([]string, 0, len(f.leadEnv))
	for _, entry := range f.leadEnv {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "ANTHROPIC_") || strings.HasPrefix(key, "CLAUDE_") || key == "CLAUDECODE" || key == "XDG_RUNTIME_DIR" {
			continue
		}
		env = append(env, entry)
	}
	for key, value := range map[string]string{
		"CLAUDE_CONFIG_DIR": filepath.Join(f.root, "real-claude"), "ANTHROPIC_BASE_URL": server,
		"ANTHROPIC_API_KEY": "local-test-only", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1", "XDG_RUNTIME_DIR": filepath.Join(f.root, "runtime"),
	} {
		env = setEnv(env, key, value)
	}
	return env
}

func TestRealClaudeInboxWaitBackgroundLimit(t *testing.T) {
	claude, err := exec.LookPath("claude")
	if err != nil {
		t.Skip("real Claude executable is not installed")
	}
	f := newPRLifecycleFixtureWithLead(t, true)
	defer f.db.Close()
	backgrounded := make(chan struct{}, 1)
	server := claudeLocalModel(t, func(call int, body string) []map[string]any {
		if call == 1 {
			return []map[string]any{{"type": "tool_use", "id": "limit_probe", "name": "Bash", "input": map[string]any{"command": "exec " + shellQuote(f.binary) + " inbox --wait", "run_in_background": true, "timeout": 1000, "description": "Observe the inbox wait at the background ceiling"}}}
		}
		if call == 2 {
			backgrounded <- struct{}{}
		}
		return []map[string]any{{"type": "text", "text": "Probe complete."}}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	command := execgroup.CommandContext(ctx, claude, "-p", "--dangerously-skip-permissions", "--setting-sources", "", "--model", "claude-sonnet-4-6", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose")
	command.Dir, command.Env = f.repo, realClaudeEnv(f, server.URL)
	stdin, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	command.Stderr = &stderr
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stdin.Close(); _ = command.Cancel(); _ = command.Wait() }()
	lines := make(chan string, 128)
	go func() {
		defer close(lines)
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 64*1024), 1<<20)
		for scanner.Scan() {
			lines <- scanner.Text()
		}
	}()
	_, _ = io.WriteString(stdin, "{\"type\":\"user\",\"message\":{\"role\":\"user\",\"content\":\"Run the background probe.\"}}\n")
	select {
	case <-backgrounded:
	case <-ctx.Done():
		t.Fatal("Claude did not start its background inbox wait")
	}
	for {
		select {
		case line, open := <-lines:
			if !open {
				t.Fatal("Claude exited before reporting the background deadline")
			}
			if strings.Contains(line, "was stopped after reaching its background time limit") {
				t.Log("real Claude: the inbox wait stopped by the configured 1000ms background deadline; no harness clock or code replacement")
				t.Log(line)
				time.Sleep(250 * time.Millisecond)
				stopLiveWatchRuntime(t, f.root)
				return
			}
		case <-ctx.Done():
			t.Fatal("real Claude did not enforce its configured background deadline")
		}
	}
}
