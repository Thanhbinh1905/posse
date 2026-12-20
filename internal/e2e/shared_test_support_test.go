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
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/confine"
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

func testConfinedWorkerCommands(t *testing.T, workspace bool) {
	if _, err := confine.ABI(); err != nil {
		t.Skip(err)
	}
	options := workerTabsOptions{}
	if workspace {
		options = workerTabsOptions{emptyFolder: true, prepareFolder: func(folder string, env []string) {
			initRepository(t, filepath.Join(folder, "app"), filepath.Join(filepath.Dir(folder), "origin.git"), env)
		}}
	}
	fixture := newWorkerTabsFixtureWithOptions(t, options)
	outside := filepath.Join(filepath.Dir(fixture.root), "worker-confinement-escape")
	if err := os.Remove(outside); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(outside) })
	repo := filepath.Join(fixture.root, "repo")
	if workspace {
		repo = filepath.Join(repo, "app")
	}
	scratch := filepath.Join(fixture.home, "scratch", "shop", "t1")
	seed := filepath.Join(fixture.root, "origin.git")
	remote := filepath.Join(scratch, "origin.git")
	gitTest(t, fixture.env, repo, "remote", "set-url", "origin", "https://github.com/acme/shop")
	gitTest(t, fixture.env, repo, "config", "url.file://"+seed+".insteadOf", "https://github.com/acme/shop")
	if err := os.WriteFile(filepath.Join(fixture.root, "wait-for-confinement"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixture.root, "codex", "auth.json"), []byte("credential"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixture.root, "outside-victim"), []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(fixture.home, "config.toml")
	config, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	config = []byte(strings.Replace(string(config), "delivery = \"local\"", "delivery = \"pr\"", 1))
	config = []byte(strings.Replace(string(config), "[profiles.deep]\nharness = \"claude\"", "[profiles.deep]\nharness = \"codex\"", 1))
	if err := os.WriteFile(configPath, config, 0600); err != nil {
		t.Fatal(err)
	}
	runPosse(t, fixture.binary, fixture.repo, fixture.env, "config", "set", "delivery", "pr", "--project", "shop")
	claude, err := os.ReadFile(filepath.Join(fixture.root, "bin", "claude"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixture.root, "bin", "codex"), claude, 0700); err != nil {
		t.Fatal(err)
	}
	gh := readTestFile(t, "testdata/t205_fake_forge.py")
	gh = strings.Replace(gh, "state_path = root / 't199-forge.json'", "state_path = Path(os.environ['POSSE_TASK_TEMP']) / 't199-forge.json'", 1)
	gh = strings.Replace(gh, "log_path = root / 't199-forge-calls.jsonl'", "log_path = Path(os.environ['POSSE_TASK_TEMP']) / 't199-forge-calls.jsonl'", 1)
	gh = strings.Replace(gh, "os.environ['POSSE_TEST_REMOTE']", "(root / 'posse-test-remote').read_text().strip()", 1)
	if err := os.WriteFile(filepath.Join(fixture.root, "posse-test-remote"), []byte(remote), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixture.root, "bin", "gh"), []byte(gh), 0700); err != nil {
		t.Fatal(err)
	}
	fixture.env = setEnv(fixture.env, "POSSE_TEST_REMOTE", remote)
	fixture.env = setEnv(fixture.env, "POSSE_TEST_CONFINE", "1")
	fixture.leadEnv = setEnv(fixture.leadEnv, "POSSE_TEST_CONFINE", "1")
	var task store.Task
	if workspace {
		brief := filepath.Join(fixture.root, "confine-workspace.md")
		if err := os.WriteFile(brief, []byte("---\ntype: change\ntitle: Confine workspace writes\nrepos: [app]\ndone_when: the test tears it down\n---\nWait.\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runPosse(t, fixture.binary, fixture.repo, fixture.leadEnv, "start", "--brief", brief, "--name", "confine-workspace")
		fixture.waitState(t, "t1", stateWorking)
		task = fixture.task(t, "t1")
	} else {
		task = fixture.start(t, "t1", "Confine nested writes", "confine-nested-writes")
	}
	if !workspace && task.MergeMode != "pr" {
		t.Fatalf("confinement publish fixture merge mode = %q", task.MergeMode)
	}
	if !waitForCondition(20*time.Second, func() bool {
		db, err := store.OpenReadOnly(fixture.home)
		if err != nil {
			return false
		}
		defer db.Close()
		_, err = db.ActionByTask(context.Background(), task.ID)
		return store.IsNotFound(err)
	}) {
		t.Fatal("Task launch intent did not finish before the Worker commands")
	}
	gitTest(t, fixture.env, fixture.root, "clone", "--bare", seed, remote)
	gitTest(t, fixture.env, repo, "config", "--unset", "url.file://"+seed+".insteadOf")
	gitTest(t, fixture.env, repo, "config", "url.file://"+remote+".insteadOf", "https://github.com/acme/shop")
	setMirrorTestRemote(t, fixture, task.WorktreePath, workspace, remote)
	if err := os.WriteFile(filepath.Join(fixture.root, "check-confinement"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	result := filepath.Join(fixture.home, "scratch", fixture.project(t).Name, "t1", "confinement-result")
	commandsPath := filepath.Join(filepath.Dir(result), "posse-commands")
	if !waitForCondition(20*time.Second, func() bool {
		_, resultErr := os.Stat(result)
		commands, commandsErr := os.ReadFile(commandsPath)
		_, doneErr := os.Stat(filepath.Join(filepath.Dir(result), "signal-done-complete"))
		return resultErr == nil && commandsErr == nil && doneErr == nil && strings.Contains(string(commands), "brief turn ")
	}) {
		t.Fatal("Worker did not record confinement and Posse command evidence")
	}
	output, err := os.ReadFile(result)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"outside write", "outside rename", "outside link", "outside truncate", "credential write", "credential replace", "credential relink", "credential remove", "main ref", "root checkout"} {
		if !strings.Contains(string(output), want+" denied: ") {
			t.Fatalf("confinement result does not show %q denied: %s", want, output)
		}
	}
	if !strings.Contains(string(output), "commit ok") || strings.Contains(string(output), "commit warned") || strings.Contains(string(output), "unexpectedly succeeded") || !strings.Contains(string(output), unguardedWorkerResult) {
		t.Fatalf("confinement result = %s", output)
	}
	if got, err := os.ReadFile(filepath.Join(fixture.root, "outside-victim")); err != nil || string(got) != "original" {
		t.Fatalf("outside file = %q, %v; want unchanged", got, err)
	}
	privateCodexHome := filepath.Join(fixture.home, "projects", fixture.project(t).Name, "tasks", "t1", "harness-home", "config")
	if got, err := os.ReadFile(filepath.Join(privateCodexHome, "auth.json")); err != nil || string(got) != "credential" {
		t.Fatalf("private Codex credential = %q, %v; want the unchanged copy", got, err)
	}
	if info, err := os.Lstat(filepath.Join(privateCodexHome, "auth.json")); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("private Codex credential = %v, %v; want a regular file", info, err)
	}
	if marker, err := os.ReadFile(filepath.Join(filepath.Dir(result), "confinement-marker")); err != nil || strings.TrimSpace(string(marker)) != mustEvalSymlinks(t, fixture.home) {
		t.Fatalf("Worker confinement marker = %q, %v; want the Posse home after the wrapper applies Landlock", marker, err)
	}
	if !workspace {
		if !strings.Contains(string(output), "posse: refusing push to protected target refs/heads/main") {
			t.Fatalf("target push did not reach the mirror hook: %s", output)
		}
		commitLog := readTestFile(t, filepath.Join(filepath.Dir(result), "commit.log"))
		if strings.Contains(commitLog, "packed-refs.lock") {
			t.Fatalf("confined commit still warns about shared refs: %s", commitLog)
		}
	}
	commands, err := os.ReadFile(commandsPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(commands) != "show ok\nbrief ok\nskill-use ok\nskill-hook ok\nheredoc ok\npublish ok\npublish refresh ok\nsignal ok\nbrief turn ok\nsignal done ok\n" {
		t.Fatalf("Worker Posse commands under confinement = %s", commands)
	}
	if posseOutput, err := os.ReadFile(filepath.Join(filepath.Dir(result), "posse-output")); err != nil || strings.Contains(strings.ToLower(string(posseOutput)), "permission denied") {
		t.Fatalf("Worker Posse command output = %s, %v; want no denied write", posseOutput, err)
	}
	if _, err := os.Stat(outside); !os.IsNotExist(err) {
		t.Fatalf("nested child wrote outside the Sandbox: %v", err)
	}
	fixture.env = setEnv(fixture.env, "POSSE_TASK_TEMP", scratch)
	if output := runWatchPass(t, fixture.binary, fixture.repo, fixture.env); !strings.Contains(output, "watch_pass: done") {
		t.Fatalf("Watch pass output = %s", output)
	}
	db, err := store.OpenReadOnly(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	skillUses, err := db.TaskSkillUses(context.Background(), task.ID)
	if err != nil || skillUses["posse-unslop"] != 1 || skillUses["posse-deslop"] != 1 {
		t.Fatalf("confined Worker skill uses = %v, %v; want posse-unslop and posse-deslop recorded once", skillUses, err)
	}
}

func workerWorkspaceLabelForE2E(task store.Task) string {
	name := task.ShortName
	id := "t" + strconv.Itoa(task.Seq)
	if name == "" {
		name = task.Title
	}
	if name == id || strings.HasSuffix(name, "-"+id) {
		return "└ " + name
	}
	return "└ " + name + "-" + id
}

func assertReadSkills(t *testing.T, session, path string, want []string) {
	t.Helper()
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%s read no injected skills: %v", session, err)
	}
	read := map[string]bool{}
	for _, match := range regexp.MustCompile(`(?m)^name: (\S+)$`).FindAllStringSubmatch(string(contents), -1) {
		read[match[1]] = true
	}
	got := make([]string, 0, len(read))
	for name := range read {
		got = append(got, name)
	}
	sort.Strings(got)
	want = append([]string(nil), want...)
	sort.Strings(want)
	if !slices.Equal(got, want) {
		t.Fatalf("%s read skills %v, want %v", session, got, want)
	}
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
