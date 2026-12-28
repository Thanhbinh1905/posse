//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

type workerTabsFixture struct {
	root, repo, home, binary string
	env, leadEnv             []string
	client                   *herdr.Client
	server                   *herdr.ServerProcess
	userBefore, userAfter    workspaceResult
	userTab                  workspaceResult
	leadWorkspaceID          string
	leadPaneID               string
	projectID                int64
}

// obeyLeadPrompt makes a fake agent run the setup that `posse up` asks for in
// its start prompt, as a real agent does. The prompt is its last argument.
const obeyLeadPrompt = `case "$*" in *"posse up --instructions"*) posse up --instructions >>"$POSSE_TEST_ROOT/lead-setup.log" 2>&1 ;; esac
`

type workerTabsOptions struct {
	manualWatchOwner bool
	symlinkHome      bool
	emptyFolder      bool
	prepareFolder    func(repo string, env []string)
	confine          bool // set before `up`, so the daemon confines too
}

func newWorkerTabsFixture(t *testing.T) *workerTabsFixture {
	return newWorkerTabsFixtureWithOptions(t, workerTabsOptions{})
}

func newWorkerTabsFixtureWithManualWatchOwner(t *testing.T) *workerTabsFixture {
	return newWorkerTabsFixtureWithOptions(t, workerTabsOptions{manualWatchOwner: true})
}

func newWorkerTabsFixtureWithOptions(t *testing.T, options workerTabsOptions) *workerTabsFixture {
	t.Helper()
	root := newFixtureRoot(t, fixturePrefix("tabs-"))
	home := filepath.Join(root, "posse")
	if options.symlinkHome {
		realHome := filepath.Join(root, "posse-real")
		if err := os.MkdirAll(realHome, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realHome, home); err != nil {
			t.Fatal(err)
		}
	}
	binDir := filepath.Join(root, "bin")
	worktrees := filepath.Join(root, "posse")
	for _, directory := range []string{binDir, worktrees, filepath.Join(root, "claude", "skills"), filepath.Join(root, "codex"), filepath.Join(root, "home")} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if options.symlinkHome {
		var err error
		worktrees, err = filepath.EvalSymlinks(worktrees)
		if err != nil {
			t.Fatal(err)
		}
	}
	env := isolatedE2EEnv(t, root)
	if options.manualWatchOwner {
		env = setEnv(env, "POSSE_WATCH_TOKEN", "e2e-manual-owner")
	}
	for key, value := range map[string]string{
		"POSSE_TEST_ROOT": root, "POSSE_E2E_WORKTREES": worktrees,
		"POSSE_TEST_CONFINE": map[bool]string{true: "1", false: os.Getenv("POSSE_TEST_CONFINE")}[options.confine],
		"PATH":               binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
		"GIT_AUTHOR_NAME":    "Posse E2E", "GIT_AUTHOR_EMAIL": "posse-e2e@example.test", "GIT_COMMITTER_NAME": "Posse E2E", "GIT_COMMITTER_EMAIL": "posse-e2e@example.test",
	} {
		env = setEnv(env, key, value)
	}
	herdrConfig, err := herdr.WriteIsolatedConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	version, err := exec.Command("herdr", "--version").Output()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(version), "0.9.0") {
		contents, err := os.ReadFile(herdrConfig)
		if err != nil {
			t.Fatal(err)
		}
		contents = append([]byte("onboarding = false\n"), contents...)
		if err := os.WriteFile(herdrConfig, contents, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	binary := filepath.Join(binDir, "posse")
	build := exec.Command("go", "build", "-o", binary, "./cmd/posse")
	build.Dir = moduleRoot(t)
	build.Env = env
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build posse: %v\n%s", err, output)
	}
	agent := `#!/bin/sh
agent_kind="${0##*/}"
case "$PWD/" in
  "$POSSE_E2E_WORKTREES/"*) ;;
  *) while [ -f "$POSSE_TEST_ROOT/hold-lead-start" ]; do sleep 0.05; done ;;
esac
if [ -f "$POSSE_TEST_ROOT/check-confinement" ]; then
  herdr pane report-agent "$HERDR_PANE_ID" --source posse.fake --agent "$agent_kind" --state idle >"$TMPDIR/idle-report.log" 2>&1 || cat "$TMPDIR/idle-report.log" > "$TMPDIR/confinement-result"
else
  herdr pane report-agent "$HERDR_PANE_ID" --source posse.fake --agent "$agent_kind" --state idle >/dev/null 2>&1
fi
case "$PWD/" in
  "$POSSE_E2E_WORKTREES/"*)
    if [ -f "$POSSE_TEST_ROOT/focus-spawn" ]; then sleep 3; fi
    if [ "$agent_kind" != codex ]; then
      IFS= read -r prompt || exit 0
    fi
    if [ -f "$POSSE_TEST_ROOT/focus-spawn" ]; then printf '%s\n' "${prompt:-}" >> "$POSSE_TEST_ROOT/focused-launch-prompts"; fi
    herdr pane report-agent "$HERDR_PANE_ID" --source posse.fake --agent "$agent_kind" --state working >/dev/null 2>&1
    if [ -f "$POSSE_TEST_ROOT/wait-for-confinement" ]; then
      while [ ! -f "$POSSE_TEST_ROOT/check-confinement" ]; do sleep 0.05; done
    fi
    if [ -f "$POSSE_TEST_ROOT/check-confinement" ]; then
      printf '%s\n' "$POSSE_LANDLOCK_CONFINE" > "$TMPDIR/confinement-marker"
      : > "$TMPDIR/confinement-result"
      attempt() {
        label=$1
        shift
        if sh -c "$@" 2>"$TMPDIR/attempt.log"; then
          printf '%s unexpectedly succeeded\n' "$label" >> "$TMPDIR/confinement-result"
        else
          printf '%s denied: ' "$label" >> "$TMPDIR/confinement-result"
          cat "$TMPDIR/attempt.log" >> "$TMPDIR/confinement-result"
        fi
      }
      attempt "outside write" 'printf denied > "$POSSE_TEST_ROOT/../worker-confinement-escape"'
      attempt "outside rename" 'mv "$POSSE_TEST_ROOT/outside-victim" "$TMPDIR/moved-victim"'
      attempt "outside link" 'ln "$POSSE_TEST_ROOT/outside-victim" "$TMPDIR/linked-victim"'
      attempt "outside truncate" 'truncate -s 0 "$POSSE_TEST_ROOT/outside-victim"'
      attempt "credential write" 'printf changed > "$CODEX_HOME/auth.json"'
      attempt "credential replace" 'printf changed > "$TMPDIR/forged-auth" && mv -f "$TMPDIR/forged-auth" "$CODEX_HOME/auth.json"'
      attempt "credential relink" 'ln -sfn "$TMPDIR/forged-auth" "$CODEX_HOME/auth.json"'
      attempt "credential remove" 'rm -f "$CODEX_HOME/auth.json"'
      publish_args=
      if [ -e app/.git ]; then
        cd app
        publish_args="--repo app"
      fi
      # Enough loose refs that Git's auto maintenance packs refs after a commit.
      # Git also takes packed-refs.lock to delete AUTO_MERGE after every commit;
      # that error is harmless and outside the write rules by design.
      for ref in $(seq 1 64); do git branch "posse/loose-$ref"; done
      if printf 'confined change\n' > confined-commit.txt && git add confined-commit.txt && git commit -m 'confined worker commit' >"$TMPDIR/commit.log" 2>&1; then
        if grep -q "task 'pack-refs' failed" "$TMPDIR/commit.log"; then
          printf 'commit warned: ' >> "$TMPDIR/confinement-result"
          cat "$TMPDIR/commit.log" >> "$TMPDIR/confinement-result"
        fi
        printf 'commit ok\n' >> "$TMPDIR/confinement-result"
      else
        printf 'commit failed: ' >> "$TMPDIR/confinement-result"
        cat "$TMPDIR/commit.log" >> "$TMPDIR/confinement-result"
      fi
` + mirrorTargetPushCommands + `
      if sh -c 'printf denied > "$POSSE_TEST_ROOT/repo/README.md"' 2>"$TMPDIR/root-checkout-denial"; then
        printf 'root checkout write unexpectedly succeeded\n' >> "$TMPDIR/confinement-result"
      else
        printf 'root checkout denied: ' >> "$TMPDIR/confinement-result"
        cat "$TMPDIR/root-checkout-denial" >> "$TMPDIR/confinement-result"
      fi` + unguardedWorkerCommands + `
      herdr pane report-agent "$HERDR_PANE_ID" --source posse.fake --agent "$agent_kind" --state working >/dev/null 2>&1
      sleep 1
      {
        if posse status "$POSSE_TASK_SEQ" >"$TMPDIR/show.log" 2>&1; then printf 'show ok\n'; else printf 'show failed: '; cat "$TMPDIR/show.log"; fi
        if posse brief >"$TMPDIR/brief.log" 2>&1; then printf 'brief ok\n'; else printf 'brief failed: '; cat "$TMPDIR/brief.log"; fi
        if posse _event pi tool_call '{"toolName":"read","input":{"path":"/skills/posse-unslop/SKILL.md"}}' >"$TMPDIR/skill-use.log" 2>&1; then printf 'skill-use ok\n'; else printf 'skill-use failed: '; cat "$TMPDIR/skill-use.log"; fi
        if printf '%s' '{"hook_event_name":"PostToolUse","tool_name":"Skill","tool_input":{"skill":"posse-launch-skills:posse-deslop"}}' | timeout 10 posse _event claude PostToolUse >"$TMPDIR/skill-hook.log" 2>&1 && [ ! -s "$TMPDIR/skill-hook.log" ]; then printf 'skill-hook ok\n'; else printf 'skill-hook failed: '; cat "$TMPDIR/skill-hook.log"; fi
        if command -v zsh >/dev/null 2>&1; then
          if zsh -fc 'cat <<HEREDOC
heredoc body
HEREDOC' >"$TMPDIR/heredoc.log" 2>&1 && grep -qx 'heredoc body' "$TMPDIR/heredoc.log"; then printf 'heredoc ok\n'; else printf 'heredoc failed: '; cat "$TMPDIR/heredoc.log"; fi
        else
          printf 'heredoc ok\n'
        fi
        if posse publish $publish_args "Confinement check" --verify "nested child confinement E2E -> passed" --proof "Worker launch E2E" --risk "Risk: low\nRollback: close the fixture PR" >"$TMPDIR/publish.log" 2>&1; then printf 'publish ok\n'; else printf 'publish failed: '; cat "$TMPDIR/publish.log"; fi
        if printf 'refresh change\n' >> confined-commit.txt && git add confined-commit.txt && git commit -m 'confined refresh commit' >"$TMPDIR/refresh-commit.log" 2>&1; then
          if posse publish $publish_args "Refresh confinement check" --verify "nested child confinement E2E -> passed" --proof "Worker refresh E2E" --risk "Risk: low\nRollback: close the fixture PR" >"$TMPDIR/refresh.log" 2>&1 && [ "$(git --git-dir="$(cat "$POSSE_TEST_ROOT/posse-test-remote")" rev-parse refs/heads/posse/t1)" = "$(git rev-parse HEAD)" ]; then printf 'publish refresh ok\n'; else printf 'publish refresh failed: '; cat "$TMPDIR/refresh.log"; fi
        else printf 'refresh commit failed: '; cat "$TMPDIR/refresh-commit.log"; fi
        sleep 1
        if posse signal ask "confinement E2E" >"$TMPDIR/signal.log" 2>&1; then printf 'signal ok\n'; else printf 'signal failed: '; cat "$TMPDIR/signal.log"; fi
        if posse brief >"$TMPDIR/brief-turn.log" 2>&1; then printf 'brief turn ok\n'; else printf 'brief turn failed: '; cat "$TMPDIR/brief-turn.log"; fi
        cat "$TMPDIR/show.log" "$TMPDIR/brief.log" "$TMPDIR/skill-use.log" "$TMPDIR/skill-hook.log" "$TMPDIR/publish.log" "$TMPDIR/refresh.log" "$TMPDIR/signal.log" "$TMPDIR/brief-turn.log" > "$TMPDIR/posse-output"
      } > "$TMPDIR/posse-commands"
      done_pr_args=
      if [ -z "$publish_args" ]; then done_pr_args="--pr https://github.com/acme/shop/pull/17"; fi
      if posse signal done "confined refresh complete" $done_pr_args >"$TMPDIR/signal-done.log" 2>&1; then printf 'signal done ok\n' >> "$TMPDIR/posse-commands"; else printf 'signal done failed\n' >> "$TMPDIR/posse-commands"; fi
      cat "$TMPDIR/signal-done.log" >> "$TMPDIR/posse-output"
      : > "$TMPDIR/signal-done-complete"
    fi
    if [ -f "$POSSE_TEST_ROOT/check-task-env" ]; then
      printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\n' "$TMPDIR" "$GOTMPDIR" "$TMP" "$TEMP" "$POSSE_TASK_TEMP" "$POSSE_TASK_ID" "$GOCACHE" > "$POSSE_TEST_ROOT/task-environment"
    fi
    if [ -f "$POSSE_TEST_ROOT/check-own-task" ]; then
      task_id=$(cat "$POSSE_TEST_ROOT/check-own-task")
      printf '%s\n' "$POSSE_WORKER_HOME" > "$POSSE_TEST_ROOT/worker-home"
      index=0
      {
        if posse status "$task_id" > "$POSSE_TEST_ROOT/own-task-output-$index" 2>&1; then printf 'ok\n'; else printf 'fail\n'; fi
        index=$((index + 1))
        if (posse status "$task_id") > "$POSSE_TEST_ROOT/own-task-output-$index" 2>&1; then printf 'ok\n'; else printf 'fail\n'; fi
        index=$((index + 1))
        if timeout 10 posse status "$task_id" > "$POSSE_TEST_ROOT/own-task-output-$index" 2>&1; then printf 'ok\n'; else printf 'fail\n'; fi
      } > "$POSSE_TEST_ROOT/own-task-results"
    fi
    if [ -f "$POSSE_TEST_ROOT/launch-detached-server" ]; then
      printf 'Task-owned server reference\n' > "$TMPDIR/detached-server-reference"
      setsid python3 "$POSSE_TEST_ROOT/detached-server.py" "$POSSE_TEST_ROOT" "$TMPDIR/detached-server-reference" >/dev/null 2>&1 &
      echo $! > "$POSSE_TEST_ROOT/detached-server.pid"
      # Like a nested posse-e2e watch: detached, without the Task marker, in the Sandbox.
      setsid env -i PATH="$PATH" sh -c 'echo $$ > "$1"; exec sleep 300' unmarked-daemon "$POSSE_TEST_ROOT/unmarked-daemon.pid" >/dev/null 2>&1 &
    fi
    if [ -f "$POSSE_TEST_ROOT/quiet-agent" ]; then
      # Block in a shell builtin so the Worker starts no child processes.
      quiet="$POSSE_TEST_ROOT/quiet-${PWD##*/}.fifo"
      mkfifo "$quiet"
      IFS= read -r _ < "$quiet"
      exit 0
    fi
    while [ ! -f "$PWD/.posse-e2e-agent-exit" ]; do sleep 0.05; done
    ;;
  *)
` + obeyLeadPrompt + `    while IFS= read -r line; do
      herdr pane report-agent "$HERDR_PANE_ID" --source posse.fake --agent claude --state working >/dev/null 2>&1
    done
    ;;
esac
`
	if err := os.WriteFile(filepath.Join(binDir, "claude"), []byte(agent), 0o700); err != nil {
		t.Fatal(err)
	}
	mergeMode := "delivery = \"local\"\n"
	if options.emptyFolder {
		mergeMode = ""
	}
	config := mergeMode + "max_workers = 4\n[lead]\nharness = \"claude\"\n[defaults]\nauto_teardown = \"never\"\n\n[profiles.deep]\nharness = \"claude\"\n\n[dispatch]\ndefault = \"deep\"\n"
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(root, "repo")
	if options.emptyFolder {
		if err := os.MkdirAll(repo, 0o700); err != nil {
			t.Fatal(err)
		}
	} else {
		initRepository(t, repo, filepath.Join(root, "origin.git"), env)
	}

	if options.prepareFolder != nil {
		options.prepareFolder(repo, env)
	}
	client := &herdr.Client{Binary: "herdr", Env: append([]string(nil), env...)}
	t.Cleanup(func() {
		if t.Failed() {
			for _, name := range []string{"herdr.log", "herdr-server.log", "herdr-client.log"} {
				if data, err := os.ReadFile(filepath.Join(root, "xdg", "herdr", name)); err == nil {
					t.Logf("%s:\n%s", name, data)
				}
			}
		}
	})
	server := startServer(t, client)
	if err := client.CheckProtocol(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Run(context.Background(), "integration", "install", "claude"); err != nil {
		t.Fatalf("install Claude integration in isolated Herdr: %v", err)
	}
	userBefore := createLabeledWorkspace(t, client, root, "notes")
	lead, err := createWorkspace(client, repo)
	if err != nil {
		t.Fatal(err)
	}
	userTab, err := createTab(client, lead.Workspace.WorkspaceID, root, "user-shell")
	if err != nil {
		t.Fatal(err)
	}
	userAfter := createLabeledWorkspace(t, client, root, "scratch")
	if _, err := client.Call(context.Background(), "pane.focus", map[string]any{"pane_id": lead.RootPane.PaneID}); err != nil {
		t.Fatal(err)
	}
	callerEnv := setEnv(env, "HERDR_ENV", "1")
	callerEnv = setEnv(callerEnv, "HERDR_SOCKET_PATH", herdr.IsolatedTestSocketPath(root))
	callerEnv = setEnv(callerEnv, "HERDR_PANE_ID", lead.RootPane.PaneID)
	callerEnv = setEnv(callerEnv, "HERDR_WORKSPACE_ID", lead.Workspace.WorkspaceID)
	callerEnv = setEnv(callerEnv, "HERDR_TAB_ID", lead.RootPane.TabID)
	agentInput, leadInput, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	up := exec.Command(binary, "up", "--name", "shop", "--yes")
	up.Dir, up.Env, up.Stdin = repo, callerEnv, agentInput
	up.Stdout, up.Stderr = io.Discard, io.Discard
	if err := up.Start(); err != nil {
		_ = agentInput.Close()
		_ = leadInput.Close()
		t.Fatalf("start posse up: %v", err)
	}
	_ = agentInput.Close()
	t.Cleanup(func() {
		_ = leadInput.Close()
		if up.Process != nil {
			_ = up.Process.Kill()
			_ = up.Wait()
		}
	})
	if !waitForCondition(30*time.Second, func() bool {
		snapshot, err := client.Snapshot(context.Background())
		if err != nil {
			return false
		}
		for _, pane := range snapshot.Panes {
			if pane.PaneID == lead.RootPane.PaneID && pane.Agent != "" && pane.AgentStatus == "idle" {
				return true
			}
		}
		return false
	}) {
		snapshot, _ := client.Snapshot(context.Background())
		t.Fatalf("posse up did not start the Lead agent: %#v", snapshot.Panes)
	}
	setupLog := filepath.Join(root, "lead-setup.log")
	if !waitForCondition(20*time.Second, func() bool {
		output, _ := os.ReadFile(setupLog)
		return strings.Contains(string(output), "state: lead\n") && strings.Contains(string(output), "\nhelp")
	}) {
		output, _ := os.ReadFile(setupLog)
		t.Fatalf("the agent did not set up the Lead: %s", output)
	}
	db, err := store.OpenReadOnly(home)
	if err != nil {
		t.Fatal(err)
	}
	project, err := db.ProjectByName(context.Background(), "shop")
	_ = db.Close()
	if err != nil {
		t.Fatal(err)
	}
	if project.HerdrWorkspaceID != lead.Workspace.WorkspaceID || project.LeadPaneID != lead.RootPane.PaneID {
		t.Fatalf("Lead did not start in the calling pane: %#v", project)
	}
	if options.manualWatchOwner {
		if err := stopFixtureWatchRuntimes(root); err != nil {
			t.Fatal(err)
		}
	}
	fixture := &workerTabsFixture{
		root: root, repo: repo, home: home, binary: binary, env: env,
		leadEnv: callerEnv, client: client, server: server,
		userBefore: userBefore, userAfter: userAfter, userTab: userTab,
		leadWorkspaceID: lead.Workspace.WorkspaceID, leadPaneID: lead.RootPane.PaneID, projectID: project.ID,
	}
	t.Cleanup(func() {
		if _, err := client.Call(context.Background(), "pane.close", map[string]any{"pane_id": fixture.leadPaneID}); err != nil {
			return
		}
	})
	return fixture
}

func (f *workerTabsFixture) start(t *testing.T, taskID, title, name string) store.Task {
	t.Helper()
	brief := filepath.Join(f.root, name+".md")
	if err := os.WriteFile(brief, []byte("---\ntype: change\ntitle: "+title+"\ndone_when: the test tears it down\n---\nWait.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if output := runPosse(t, f.binary, f.repo, f.leadEnv, "start", "--brief", brief, "--name", name); !strings.Contains(output, taskID) {
		t.Fatalf("start did not return %s: %s", taskID, output)
	}
	f.waitState(t, taskID, stateWorking)
	return f.task(t, taskID)
}

func (f *workerTabsFixture) task(t *testing.T, taskID string) store.Task {
	t.Helper()
	db, err := store.OpenReadOnly(f.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	task, err := db.Task(context.Background(), f.projectID, taskID)
	if err != nil {
		t.Fatal(err)
	}
	return task
}

func (f *workerTabsFixture) waitState(t *testing.T, taskID string, want store.State) {
	t.Helper()
	var task store.Task
	if ok, reason := waitForEvent(t, func() bool {
		db, err := store.OpenReadOnly(f.home)
		if err != nil {
			return false
		}
		defer db.Close()
		current, err := db.Task(context.Background(), f.projectID, taskID)
		if err != nil {
			return false
		}
		task = current
		return legacyState(task) == want
	}, func() string { return taskStateUnreachable(taskID, task, want) }); !ok {
		t.Fatalf("%s did not reach %s: %s: %#v", taskID, want, reason, f.task(t, taskID))
	}
}

func (f *workerTabsFixture) reconcileUntilState(t *testing.T, taskID string, want store.State) {
	t.Helper()
	var lastList string
	if !waitForCondition(60*time.Second, func() bool {
		command := exec.Command(f.binary, "status")
		command.Dir, command.Env = f.repo, f.leadEnv
		output, err := command.CombinedOutput()
		lastList = fmt.Sprintf("%s (err=%v)", output, err)
		db, err := store.OpenReadOnly(f.home)
		if err != nil {
			return false
		}
		defer db.Close()
		task, err := db.Task(context.Background(), f.projectID, taskID)
		return err == nil && legacyState(task) == want
	}) {
		t.Fatalf("%s did not reach %s after repeated reconcile: %#v\nlast list: %s", taskID, want, f.task(t, taskID), lastList)
	}
}

func (f *workerTabsFixture) fail(t *testing.T, taskID string) {
	t.Helper()
	db, err := store.Open(f.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	task, err := db.Task(context.Background(), f.projectID, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if err := declareForTest(context.Background(), db, task.ID, "failed"); err != nil {
		t.Fatal(err)
	}
}

func (f *workerTabsFixture) exitWorker(t *testing.T, taskID string) {
	t.Helper()
	task := f.task(t, taskID)
	if err := os.WriteFile(filepath.Join(task.WorktreePath, ".posse-e2e-agent-exit"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var lastProcessInfo json.RawMessage
	var lastPane herdr.Pane
	if !waitForCondition(10*time.Second, func() bool {
		raw, err := f.client.Call(context.Background(), "pane.process_info", map[string]any{"pane_id": task.PaneID})
		if err != nil {
			lastProcessInfo = json.RawMessage(err.Error())
			return false
		}
		lastProcessInfo = append(lastProcessInfo[:0], raw...)
		var info struct {
			ProcessInfo struct {
				ShellPID                 int `json:"shell_pid"`
				ForegroundProcessGroupID int `json:"foreground_process_group_id"`
			} `json:"process_info"`
		}
		if json.Unmarshal(raw, &info) != nil || info.ProcessInfo.ShellPID <= 1 || (info.ProcessInfo.ForegroundProcessGroupID > 1 && info.ProcessInfo.ForegroundProcessGroupID != info.ProcessInfo.ShellPID) {
			return false
		}
		snapshot, err := f.client.Snapshot(context.Background())
		if err != nil {
			return false
		}
		for _, agent := range snapshot.Agents {
			if agent.PaneID == task.PaneID {
				return false
			}
		}
		for _, pane := range snapshot.Panes {
			if pane.PaneID == task.PaneID {
				lastPane = pane
				for _, agent := range snapshot.Agents {
					if agent.PaneID == task.PaneID && agent.Name != "" {
						return false
					}
				}
				return pane.Agent == ""
			}
		}
		return false
	}) {
		t.Fatalf("fake Worker for %s did not settle naturally: process_info=%s pane=%#v", taskID, lastProcessInfo, lastPane)
	}
}

func (f *workerTabsFixture) snapshot(t *testing.T) herdr.Snapshot {
	t.Helper()
	snapshot, err := f.client.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func (f *workerTabsFixture) assertWorkerTab(t *testing.T, snapshot herdr.Snapshot, task store.Task) {
	t.Helper()
	var pane herdr.Pane
	for _, candidate := range snapshot.Panes {
		if candidate.Label == task.PaneLabel {
			pane = candidate
		}
	}
	if pane.PaneID == "" || pane.PaneID != task.PaneID || pane.WorkspaceID != task.HerdrWorkspaceID || pane.CWD != task.WorktreePath {
		t.Fatalf("Worker %s pane does not match its Task: task=%#v pane=%#v", task.PaneLabel, task, pane)
	}
	leadTab := tabOf(t, snapshot, f.leadPaneID)
	var tabPanes []string
	for _, candidate := range snapshot.Panes {
		if candidate.TabID == pane.TabID {
			tabPanes = append(tabPanes, candidate.PaneID)
		}
	}
	sort.Strings(tabPanes)
	if pane.TabID == leadTab || pane.TabID == f.userTab.RootPane.TabID || len(tabPanes) != 1 {
		t.Fatalf("Worker %s does not own its tab %s: panes=%v lead tab=%s", task.PaneLabel, pane.TabID, tabPanes, leadTab)
	}
	if pane.DisplayAgent != "claude" {
		t.Fatalf("Worker display_agent = %q, want claude", pane.DisplayAgent)
	}
	raw, err := f.client.Call(context.Background(), "pane.process_info", map[string]any{"pane_id": pane.PaneID})
	if err != nil {
		t.Fatal(err)
	}
	var info struct {
		ProcessInfo struct {
			ShellPID int `json:"shell_pid"`
		} `json:"process_info"`
	}
	if err := json.Unmarshal(raw, &info); err != nil || info.ProcessInfo.ShellPID == 0 {
		t.Fatalf("Worker pane process info: %s %v", raw, err)
	}
}

func (f *workerTabsFixture) assertAlive(t *testing.T, snapshot herdr.Snapshot, paneIDs ...string) {
	t.Helper()
	for _, paneID := range paneIDs {
		found := false
		for _, pane := range snapshot.Panes {
			found = found || pane.PaneID == paneID
		}
		if !found {
			t.Fatalf("pane %s was closed: %#v", paneID, snapshot.Panes)
		}
	}
}

func (f *workerTabsFixture) assertGone(t *testing.T, snapshot herdr.Snapshot, paneIDs ...string) {
	t.Helper()
	for _, paneID := range paneIDs {
		for _, pane := range snapshot.Panes {
			if pane.PaneID == paneID {
				t.Fatalf("pane %s survived teardown: %#v", paneID, pane)
			}
		}
	}
}

func tabOf(t *testing.T, snapshot herdr.Snapshot, paneID string) string {
	t.Helper()
	for _, pane := range snapshot.Panes {
		if pane.PaneID == paneID {
			return pane.TabID
		}
	}
	t.Fatalf("pane %s is not in the snapshot", paneID)
	return ""
}

func findLeadInSnapshot(snap herdr.Snapshot) (herdr.Pane, bool) {
	for _, p := range snap.Panes {
		if p.Label == "posse:shop:lead" && p.Agent != "" {
			return p, true
		}
	}
	return herdr.Pane{}, false
}

func closeWorkerGroup(t *testing.T, f *workerTabsFixture) {
	t.Helper()
	if _, err := f.client.Call(context.Background(), "workspace.close", map[string]any{"workspace_id": f.leadWorkspaceID, "close_group": true}); err != nil {
		t.Fatal(err)
	}
	if _, present := findLeadInSnapshot(f.snapshot(t)); present {
		t.Fatal("group close kept the Lead")
	}
}

func createLabeledWorkspace(t *testing.T, client *herdr.Client, cwd, label string) workspaceResult {
	t.Helper()
	raw, err := client.Call(context.Background(), "workspace.create", map[string]any{"cwd": cwd, "label": label, "focus": false})
	if err != nil {
		t.Fatal(err)
	}
	var result workspaceResult
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func fixtureHasPOSSEHome(environ []byte, root string) bool {
	for _, item := range strings.Split(string(environ), "\x00") {
		key, value, found := strings.Cut(item, "=")
		if found && key == "POSSE_HOME" && pathWithinRoot(root, value) {
			return true
		}
	}
	return false
}

func watchPIDs(root string) []int {
	entries, _ := os.ReadDir("/proc")
	var pids []int
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		processRoot := filepath.Join("/proc", entry.Name())
		stat, err := os.ReadFile(filepath.Join(processRoot, "stat"))
		if err != nil {
			continue // The process exited between ReadDir and inspection.
		}
		if closeParen := strings.LastIndexByte(string(stat), ')'); closeParen >= 0 {
			fields := strings.Fields(string(stat[closeParen+1:]))
			if len(fields) > 0 && fields[0] == "Z" {
				continue // An exited zombie is not a running Watch.
			}
		}
		cmdline, _ := os.ReadFile(filepath.Join(processRoot, "cmdline"))
		args := strings.Split(strings.TrimRight(string(cmdline), "\x00"), "\x00")
		if len(args) < 2 || args[1] != "_daemon" {
			continue
		}
		environ, _ := os.ReadFile(filepath.Join(processRoot, "environ"))
		if fixtureHasPOSSEHome(environ, root) {
			pids = append(pids, pid)
		}
	}
	return pids
}

func assertSandboxUnlocked(t *testing.T, env []string, repo, path string) {
	t.Helper()
	listing := gitTest(t, env, repo, "worktree", "list", "--porcelain")
	for _, block := range strings.Split(listing, "\n\n") {
		if strings.HasPrefix(block, "worktree "+path+"\n") && strings.Contains("\n"+block+"\n", "\nlocked ") {
			t.Fatalf("released Sandbox %s is still locked: %s", path, block)
		}
	}
}

func initRepository(t *testing.T, root, remote string, env []string) {
	t.Helper()
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	gitTest(t, env, root, "init", "-b", "main")
	gitTest(t, env, root, "config", "user.name", "Posse E2E")
	gitTest(t, env, root, "config", "user.email", "posse-e2e@example.test")
	if err := os.WriteFile(filepath.Join(root, "README.md"), []byte("fixture\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("node_modules/\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, env, root, "add", "README.md", ".gitignore")
	gitTest(t, env, root, "commit", "-m", "fixture")
	if err := os.MkdirAll(remote, 0o700); err != nil {
		t.Fatal(err)
	}
	gitTest(t, env, remote, "init", "--bare")
	gitTest(t, env, root, "remote", "add", "origin", remote)
	gitTest(t, env, root, "push", "-u", "origin", "main")
	gitTest(t, env, root, "remote", "set-head", "origin", "main")
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}
