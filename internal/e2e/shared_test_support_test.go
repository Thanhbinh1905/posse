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

	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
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

func showAfterActiveTeardown(t *testing.T, f *prLifecycleFixture, taskID string) string {
	t.Helper()
	command := exec.Command(f.binary, "status", taskID)
	command.Dir, command.Env = f.repo, f.leadEnv
	output, err := command.CombinedOutput()
	result, err := finishShowAfterTeardown(t, f, taskID, output, err)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

type stressWorker struct {
	taskID int64
	seq    int
	cwd    string
	env    []string
}

func createStressWorkers(t *testing.T, f *prLifecycleFixture, workerCount int, branchFor func(int) string) []stressWorker {
	t.Helper()
	client := herdr.NewWithEnv("herdr", f.env)
	ctx := context.Background()
	workers := make([]stressWorker, 0, workerCount)
	for seq := 1; seq <= workerCount; seq++ {
		label := fmt.Sprintf("posse:shop:t%d", seq)
		worker, err := createTab(client, f.project.HerdrWorkspaceID, f.repo, label)
		if err != nil {
			t.Fatalf("create isolated Worker %d pane: %v", seq, err)
		}
		if _, err := client.Call(ctx, "pane.rename", map[string]any{"pane_id": worker.RootPane.PaneID, "label": label}); err != nil {
			t.Fatalf("label isolated Worker %d pane: %v", seq, err)
		}
		branch := branchFor(seq)
		taskID, err := f.db.CreateTask(ctx, f.project.ID, store.Task{
			Seq: seq, Type: "change", Title: fmt.Sprintf("Concurrent store stress %d", seq), ShortName: fmt.Sprintf("concurrent-store-stress-%d", seq),
			Profile: "deep", MergeMode: "local", Branch: branch, BaseRef: "main",
			HerdrWorkspaceID: f.project.HerdrWorkspaceID, PaneID: worker.RootPane.PaneID,
			PaneLabel: label, AgentName: "claude", AutonomyReview: "ask", AutonomyMerge: "ask",
		})
		if err != nil {
			t.Fatalf("create isolated Worker %d Task: %v", seq, err)
		}
		path := filepath.Join(f.root, "posse", "pool", fmt.Sprintf("t%d", seq))
		if err := f.db.SetTaskWorktree(ctx, taskID, path); err != nil {

			t.Fatalf("acquire isolated Worker %d Sandbox: %v", seq, err)
		}
		gitTest(t, f.env, f.repo, "worktree", "add", "-b", branch, path, "main")
		if err := declareForTest(ctx, f.db, taskID, "working"); err != nil {
			t.Fatalf("start isolated Worker %d Task: %v", seq, err)
		}
		workerEnv := setEnv(f.env, "HERDR_ENV", "1")
		workerEnv = setEnv(workerEnv, "HERDR_PANE_ID", worker.RootPane.PaneID)
		workerEnv = setEnv(workerEnv, "HERDR_WORKSPACE_ID", f.project.HerdrWorkspaceID)
		workerEnv = setEnv(workerEnv, "HERDR_TAB_ID", worker.RootPane.TabID)
		if _, err := client.Run(ctx, "pane", "run", worker.RootPane.PaneID, "exec bash -c 'exec -a claude sleep 3600'"); err != nil {
			t.Fatalf("start isolated Worker %d process: %v", seq, err)
		}
		if _, err := client.Run(ctx, "pane", "report-agent", worker.RootPane.PaneID, "--source", "posse.fake", "--agent", "claude", "--state", "working"); err != nil {
			t.Fatalf("mark isolated Worker %d working: %v", seq, err)
		}
		workers = append(workers, stressWorker{taskID: taskID, seq: seq, cwd: path, env: workerEnv})
	}
	return workers
}

func runStressCommand(binary, cwd string, env []string, args []string) stressCommandResult {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, binary, args...)
	command.Dir, command.Env = cwd, env
	output, err := command.CombinedOutput()
	result := stressCommandResult{args: args, output: string(output), err: err}
	if command.ProcessState != nil {
		result.cpu = command.ProcessState.UserTime() + command.ProcessState.SystemTime()
	}
	return result
}

type stressCommandResult struct {
	args   []string
	output string
	err    error
	cpu    time.Duration
}

func finishShowAfterTeardown(t *testing.T, f *prLifecycleFixture, taskID string, output []byte, err error) (string, error) {
	t.Helper()
	if err != nil && !strings.Contains(string(output), `"teardown_in_progress"`) {
		task, taskErr := f.db.Task(context.Background(), f.project.ID, taskID)
		stateRaceDuringTeardown := strings.Contains(string(output), "Task state changed concurrently") && taskErr == nil && (legacyState(task) == stateMerged || legacyState(task) == stateTornDown)
		if !stateRaceDuringTeardown {
			return "", fmt.Errorf("posse status %s: %w\n%s\nTask=%#v (%v)", taskID, err, output, task, taskErr)
		}
	}
	if !waitForCondition(30*time.Second, func() bool {
		task, taskErr := f.db.Task(context.Background(), f.project.ID, taskID)
		return taskErr == nil && legacyState(task) == stateTornDown
	}) {
		task, taskErr := f.db.Task(context.Background(), f.project.ID, taskID)
		notices, noticeErr := f.db.Notices(context.Background(), f.project.ID, false)
		return "", fmt.Errorf("Task %s Teardown did not finish: task=%#v taskErr=%v Notices=%#v noticeErr=%v show=%s", taskID, task, taskErr, notices, noticeErr, output)
	}
	command := exec.Command(f.binary, "status", taskID)
	command.Dir, command.Env = f.repo, f.leadEnv
	result, err := command.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("posse status %s after Teardown: %w\n%s", taskID, err, result)
	}
	return string(result), nil
}

type multiMemberForgeFixture struct {
	binDir, binary, home, workspace, logPath string
	env                                      []string
}

func newMultiMemberForgeFixture(t *testing.T) multiMemberForgeFixture {
	root := newFixtureRoot(t, herdr.TestRootName())
	binDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	env := isolatedE2EEnv(t, root)
	env = setEnv(env, "POSSE_TEST_ROOT", root)
	env = setEnv(env, "PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if _, err := herdr.WriteIsolatedConfig(root); err != nil {
		t.Fatal(err)
	}
	client := herdr.NewWithEnv("herdr", env)
	startServer(t, client)

	logPath := filepath.Join(root, "forge-probes.log")
	for _, cli := range []string{"glab", "gh"} {
		script := "#!/bin/sh\nprintf '%s %s\\n' '" + cli + "' \"$*\" >> \"" + logPath + "\"\nexit 1\n"
		if err := os.WriteFile(filepath.Join(binDir, cli), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	workspace := filepath.Join(root, "clouddbv1")
	members := []string{"api", "frontend", "worker", "tools"}
	repos := make([]store.ProjectRepo, 0, len(members))
	for _, member := range members {
		repo := filepath.Join(workspace, member)
		if err := os.MkdirAll(repo, 0o700); err != nil {
			t.Fatal(err)
		}
		gitTest(t, env, repo, "init", "-q", "-b", "main")
		gitTest(t, env, repo, "config", "user.name", "Posse E2E")
		gitTest(t, env, repo, "config", "user.email", "posse-e2e@example.test")
		if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte(member+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		gitTest(t, env, repo, "add", "README.md")
		gitTest(t, env, repo, "commit", "-qm", "fixture")
		gitTest(t, env, repo, "remote", "add", "origin", "https://git.paas.vn/acme/"+member+".git")
		repos = append(repos, store.ProjectRepo{Name: member, Path: member, DefaultBranch: "main", Status: store.RepoActive, OriginHost: "git.paas.vn"})
	}

	home := filepath.Join(root, "posse")
	if err := os.MkdirAll(filepath.Join(home, "projects", "clouddbv1"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("delivery = \"pr\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	project, err := db.CreateWorkspaceProject(context.Background(), "clouddbv1", workspace, repos)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	if err := db.RecordCheckoutAttempt(context.Background(), project.ID, now); err != nil {
		t.Fatal(err)
	}
	for _, member := range members {
		if err := db.RecordRepoCheckout(context.Background(), project.ID, member, now, "current", ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	binary := filepath.Join(binDir, "posse")
	build := exec.Command("go", "build", "-o", binary, "./cmd/posse")
	build.Dir = moduleRoot(t)
	build.Env = env
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build posse: %v\n%s", err, output)
	}
	return multiMemberForgeFixture{binDir: binDir, binary: binary, home: home, workspace: workspace, logPath: logPath, env: env}
}
